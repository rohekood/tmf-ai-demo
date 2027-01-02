# Notification channel provider contract

Port: `Channel` at `services/customer-engagement/internal/core/ports/ports.go:112-114`
(`Send(ctx, domain.Message) error`). Adapters: the e-mail channel over SMTP
(`services/customer-engagement/internal/adapter/channel/email.go:81-93`, `Email`, selected with
`NOTIFICATION_CHANNEL=smtp`), provider-neutral: any provider's SMTP submission service works, the
provider, the sender identity and the credentials are the owner's choice
(`real-channel-provider-selection`); and the mock `services/customer-engagement/internal/adapter/channel/log.go:12-15`
(`Log`, asserted at `log.go:20`), the default, for test and staging only. The receiver's address
comes through the `Contacts` port (`services/customer-engagement/internal/core/ports/ports.go:102-107`).

## 1. Purpose and caller

Customer Engagement sends one notification per order and type (order created, completed, held,
cancelled, not approved) when it consumes the order events, and one per bill (a new bill was
issued) when it consumes Billing's `evt.bill.issued` (`docs/interfaces/billing-invoicing.json`).
`deliver` in `services/customer-engagement/internal/usecase/engagement.go:580-617` (called by
`notify` for an order and by `BillIssued` for a bill) stores and claims the message (`inProgress`,
committed), calls `Channel.Send` with no transaction open, and marks it completed. The channel is the e-mail or SMS provider (or a gateway in front of both). A
bill and an order message use the same port and the same contract: the provider sees one `Message`
either way.

## 2. Operations

### 2.1 Send (`ports.go:113`)

Delivers one message to its receiver.

Request (`domain.Message`, `services/customer-engagement/internal/core/domain/domain.go:304-320`):

| Field | Type | Meaning |
|---|---|---|
| ID | string (UUID) | message id; the **idempotency key** |
| Type | string | `orderCreated`, `orderCompleted`, `orderHeld`, `orderCancelled`, `orderRejected`, `billIssued` (`domain.go:261-269`) |
| ChannelType | string | the channel the service was configured with: `log` or `email` (`domain.ChannelLog`, `domain.ChannelEmail`; set by `deliver`, shown to clients as `messageType`) |
| Subject | string | short subject |
| Content | string | plain-text body, for example `Your order <id> is completed.` (`domain.go:331-342`), or for a bill `Your bill <billId> for 2026-12 is ready. Total 349.78 EUR, amount due 217.80 EUR. Bill date 2026-12-25T10:00:00Z.` (`NewBillMessage`, `domain.go:395-400`) |
| CustomerID | string | opaque customer id, at most 128 characters; **the only receiver the message holds** |
| OrderID | string (UUID) | the order; empty for a bill message |
| BillID | string (UUID) | the bill (the customer's reference, also in the content); empty for an order message. Exactly one of OrderID and BillID is set |
| CreatedAt | time (UTC) | when the message was created |
| State | string | platform-internal lifecycle state (`inProgress` while the send is claimed, then `completed`, `failed`); not for the provider |
| SendTime | time pointer | platform-internal: set when the send is accepted; not for the provider |
| Attempts | int | platform-internal: number of failed sends; not for the provider |
| ClaimedAt | time pointer | platform-internal: when the claim was taken; not for the provider |

Response: success is a nil error, meaning the provider has **accepted** the message for delivery.
No delivery id is returned or stored today. Final delivery status (delivered, bounced) is not
reported back (see section 11).

### 2.2 Receiver resolution

The message holds no e-mail address or phone number. The e-mail adapter resolves the address at
send time through `Contacts.Email`, implemented by the Customer Management client
(`query.customer.get` on `customer.events` with `"contact": "email"`; the reply carries `email`
only when asked: the address of a contact medium of type Email that is valid now, the preferred one
first). The address is held in memory for one `Send` and is never stored or logged. A customer with
no usable address (none recorded, or one that is not a bare address) is `domain.ErrNoContact`. It is
not a typed fail-at-once: it is retried like any other failed send, up to `domain.MaxSendAttempts`, and
then the message becomes `failed` (see section 4; a typed definite failure is listed in section 11).
Consent: these are transactional notices (order
status, a new bill) sent to perform the contract, so no marketing consent is asked for; a
per-customer channel preference and a consent record are not built (TMF681 carries neither for a
transactional message) and would be the place to opt a customer out of a channel.

### 2.3 Erase a receiver (`Erase`, proposed optional port method; "none" for SMTP)

Depends on: owner decision 2026-12-28 (question 3 of `real-gdpr-erasure-contract`: a delete request
to every provider by default), `docs/architecture/PERSONAL_DATA.md` sections 3.14 and 4.11, the common
rules in [README.md](README.md) "Erasure at the provider", and `real-channel-provider-selection` (which
provider). The port has `Send` only. The operation is **optional per adapter**:

```go
// Eraser is implemented by an adapter whose provider has a delete or suppression API.
Erase(ctx context.Context, req EraseRequest) (EraseResult, error)
```

* **SMTP adapter (`Email`, today's only real adapter): none.** SMTP submission has no operation to
  delete a message, a log or an address, so there is nothing to send. The service does not send a
  request, and reports `provider.notification` as **`retained`** at once, with the retention at the
  provider: the provider keeps its **delivery log** (envelope, time, status, and usually the message
  subject or body sample) for its own log retention, which the data processing agreement must cap
  (section 9: not longer than its delivery log retention). **Recommendation, not decided: at most
  30 days.** The figure is a line of the agreement (`real-channel-provider-selection`), and the outcome
  `retained` must name it in `counts` or the operator's runbook, not leave it implicit.
  Rejected: reporting `erased` for SMTP (it would claim a deletion that did not happen) and leaving the
  provider out of the ledger (an erasure would look complete while the provider still holds the data).
* **A provider-specific API adapter (open, section 11)** maps `Erase` to the provider's own operation
  (delete a recipient, or the activity and suppression records of an address) and implements the same
  outcomes: `deleted`, `nothing_found` (unknown recipient), `retained` (a record the provider keeps,
  for example a suppression entry that must stay so a bounced or unsubscribed address is not mailed
  again; it is a minimal record under legitimate interest and the reason is stated).
* **Request.** `Address` (the receiver's e-mail or phone, resolved **before** the erase transaction from
  the `Contacts` port while Customer Management still holds it, and stored only in the task, **deleted
  with it**, so a stored address lives no longer than the provider's answer), `IdempotencyKey`
  `erasure-<customerRef>-notification`. Customer Engagement stores no contact itself (section 9), so
  this task is the only place a contact is held, and only while retrying.
* **Idempotent:** an unknown address is `nothing_found`. Retry with no ceiling (README rule 3).
* **Errors:** as section 4: a `404` is `nothing_found`, `429`/`5xx`/timeout is transient, `401`/`403`
  stays pending for an operator.
* **Completion:** `evt.privacy.customer.erased` with `service: provider.notification` (README rule 5).
* **Mock (`Log`):** nothing is delivered and nothing stored, so it reports `nothing_found`.
* **Own data:** customer-engagement's rows (messages, loyalty, consent, dead letters) are erased by
  its own erasure (`PERSONAL_DATA.md` section 3), not by this operation.

## 3. Idempotency

The key is `Message.ID`. The e-mail adapter sends it as the RFC 5322 `Message-ID` header
(`<Message.ID@sender-domain>`), which providers can deduplicate on. The platform sends a message
**at most once**: the claim (`inProgress`) is committed before `Send` is called and the outcome is
recorded after, so a crash between the send and the update leaves a claim that no event retry and
no operator resend within `domain.StaleClaim` (5 minutes) sends again (architecture section 3.1).
`Send` is therefore called again for the same message only by an operator's resend of a stale claim
(the first send may have reached the customer) or after a refused send released the claim. A
provider that deduplicates by `Message.ID` (for at least 24 hours, recommended) makes that one case
safe too.

## 4. Errors and mapping

The port has no typed error except `domain.ErrNoContact` and `domain.ErrCustomerLookup`; any
non-nil error is a failed send. The e-mail adapter's errors name the SMTP stage and the reply code
(`smtp recipient failed (reply 550)`) and nothing else: a server's reply text often echoes the
recipient, so it is dropped.

| Provider outcome | Adapter returns | Platform behaviour |
|---|---|---|
| Accepted (2xx) | `nil` | Message marked `completed` with the send time |
| Transient: unreachable, timeout, 5xx, 429 | non-nil error | Failure counted and the claim released; below `MaxSendAttempts` (3, `domain.go:290`) the error is returned and the event retried; at the ceiling the message becomes `failed` and the event is acknowledged for an operator (`engagement.go:600-617`) |
| Definite: invalid address, no consent, blocked recipient | non-nil error | Same path today: retried until the ceiling, then `failed`. A typed error that fails at once is a follow-up (section 11) |

An adapter's error may carry the resolved contact, so the use case does not log it
(`engagement.go:611-612`). The **adapter** logs its own cause, redacted: message id, type,
provider status code, never the address, phone number, subject or content.

## 5. Timeouts and retries

- Adapter deadline per `Send`: 10 s (`usecase.DefaultSendTimeout`), applied by the use case as the
  context deadline; the e-mail adapter bounds every SMTP step by it and closes the connection when
  the context ends. The consumer's message
  timeout is 30 s (`usecase.ConsumerMessageTimeout`, `services/customer-engagement/internal/usecase/engagement.go:42`, for the order queue; `services/customer-engagement/cmd/server/main.go:279` for the bill queue).
- Retries are made by the platform: the shared consumer redelivers the event, three attempts in all
  (`domain.go:276-278`, `cmd/server/main.go:297-305`). The adapter does not retry inside `Send` beyond
  its deadline.

## 6. Authentication and authorization

The e-mail adapter authenticates with SMTP PLAIN (`SMTP_USERNAME`, `SMTP_PASSWORD`) over STARTTLS
(`SMTP_TLS=starttls`, the default: a server that does not offer it is refused, and `none` is
refused together with credentials). The password is a Secret delivered through tmf-gitops (SOPS),
never a chart value (`docs/PRODUCTION_SECRETS.md`); it is read at start, so a rotation restarts the
pod. An API-key or OAuth provider (an HTTP API instead of SMTP) is another adapter. The sender
identity (`SMTP_FROM`, a bare address) is verified at the provider.

## 7. Service levels and limits

To be agreed and recorded here. Recommended service levels: acceptance p95 under 2 s; throughput of the order rate
with headroom (burst of at least 50 messages per second); the provider's rate limit is answered
with a retryable status; message size limits of the channel (SMS 160 characters per segment, the
adapter truncates or segments; e-mail 100 KB) are the adapter's concern. Delivery is best effort
after acceptance.

## 8. Versioning

The adapter pins the provider's API major version. Template and content changes are made in this
service (the `NewMessage` text), not at the provider, until a template contract is added.

## 9. Personal data

The provider receives the customer's contact and the message text: personal data processed on
the platform's behalf. A bill message's text adds the bill id (the reference), the period, the
total and the amount due, and the bill date: financial data about the customer, so the agreement
covers it too. The bill message carries no due date (Billing has no payment terms) and no link
(there is no customer-facing bill page yet; the reference is the bill id). A data-processing agreement is required, the provider must not keep content
longer than its delivery log retention (agreed in the agreement), and must not use the data for
anything else. The platform itself stores and logs only the opaque customer id
(`log.go:12-14`). **Erasure:** the SMTP provider has no deletion operation, so a customer's erasure
cannot remove its delivery log: it reports `retained` with the agreed retention (section 2.3).

## 10. Test double and contract test

The mock `Log` writes `notification sent` with channel, message id, type, customer id and order id
(or, for a bill message, bill id) to the log and returns nil (`log.go:23-28`, log call at `:25-26`). It logs neither subject nor content. Use only in tests
and staging. The e-mail adapter's tests (`internal/adapter/channel/email_test.go`) run it against
an in-process SMTP server that speaks STARTTLS and AUTH with a generated certificate, and the
repository tests run the whole service over a real database (`real_channel_test.go`).

A real adapter must pass a contract test, run against the mock and, in staging, against the
provider's sandbox; the e-mail adapter passes 1 to 7 against the in-process server
(`TestEmail_*`) and is to be run against the chosen provider's sandbox once there is one:

1. `Send` of a valid message returns nil.
2. `Send` twice with the same `Message.ID` delivers once (provider sandbox shows one message).
3. With the provider unreachable or slower than the deadline `Send` returns a non-nil error within
   the deadline.
4. A customer with no contact returns a non-nil error and logs no personal data.
5. The captured log output of any call contains none of: subject, content, address, phone number.
6. A cancelled context makes `Send` return promptly.
7. A bill message (`Type` `billIssued`, `BillID` set, `OrderID` empty) is accepted and de-duplicated
   by `Message.ID` exactly like an order message; its content (amounts included) is not logged.

## 11. Not implemented yet

- The erasure operation (section 2.3): the optional `Erase` method, the provider erasure task and the
  `provider.notification` confirmation. Until then an erased customer's delivery log stays at the
  provider for its own retention, and nothing records that.
- An SMS adapter, and a provider-specific API adapter (the SMTP one is provider-neutral).
- Channel preference and consent: one channel is configured for the whole service.
- A delivery id and delivery status callbacks (delivered, bounced): `Send` returns only an error.
- Typed definite failures that skip the retries (a bounced address is retried up to the ceiling).
- Templates and localisation: the text is built in `NewMessage`, English only.
- Rate limiting.
- The deployment: chart values and the Secret in tmf-gitops (`gap-025-customer-engagement-smtp-chart`).
