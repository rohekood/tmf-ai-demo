# Notification channel provider contract

Port: `Channel` at `services/customer-engagement/internal/core/ports/ports.go:98-99`
(`Send(ctx, domain.Message) error`). Mock: `services/customer-engagement/internal/adapter/channel/log.go:12-15`
(`Log`, asserted at `log.go:20`). Status: the mock is for test and staging only.

## 1. Purpose and caller

Customer Engagement sends one notification per order and type (order created, completed, held,
cancelled, not approved) when it consumes the order events, and one per bill (a new bill was
issued) when it consumes Billing's `evt.bill.issued` (`docs/interfaces/billing-invoicing.json`).
`deliver` in `services/customer-engagement/internal/usecase/engagement.go:567-605` (called by
`notify` for an order and by `BillIssued` for a bill) stores the message, calls `Channel.Send`, and
marks it completed. The channel is the e-mail or SMS provider (or a gateway in front of both). A
bill and an order message use the same port and the same contract: the provider sees one `Message`
either way.

## 2. Operations

### 2.1 Send (`ports.go:99`)

Delivers one message to its receiver.

Request (`domain.Message`, `services/customer-engagement/internal/core/domain/domain.go:304-320`):

| Field | Type | Meaning |
|---|---|---|
| ID | string (UUID) | message id; the **idempotency key** |
| Type | string | `orderCreated`, `orderCompleted`, `orderHeld`, `orderCancelled`, `orderRejected`, `billIssued` (`domain.go:259-265`) |
| ChannelType | string | the channel; today always `log` (`ChannelLog`, `domain.go:344`, `NewMessage`; `domain.go:397`, `NewBillMessage`) |
| Subject | string | short subject |
| Content | string | plain-text body, for example `Your order <id> is completed.` (`domain.go:331-342`), or for a bill `Your bill <billId> for 2026-12 is ready. Total 349.78 EUR, amount due 217.80 EUR. Bill date 2026-12-25T10:00:00Z.` (`NewBillMessage`, `domain.go:395-400`) |
| CustomerID | string | opaque customer id, at most 128 characters; **the only receiver the message holds** |
| OrderID | string (UUID) | the order; empty for a bill message |
| BillID | string (UUID) | the bill (the customer's reference, also in the content); empty for an order message. Exactly one of OrderID and BillID is set |
| CreatedAt | time (UTC) | when the message was created |
| State | string | platform-internal lifecycle state (`completed`, `failed`); not for the provider |
| SendTime | time pointer | platform-internal: set when the send is accepted; not for the provider |
| Attempts | int | platform-internal: number of failed sends; not for the provider |

Response: success is a nil error, meaning the provider has **accepted** the message for delivery.
No delivery id is returned or stored today. Final delivery status (delivered, bounced) is not
reported back (see section 11).

### 2.2 Receiver resolution

The message holds no e-mail address or phone number: `domain.go:301-303` says a real channel
"resolves the contact from Customer Management at send time". The adapter therefore needs the
customer's contact from Customer Management (the `Customers` port at `ports.go:89` resolves only the
party type today) and the customer's channel preference and consent. A customer with no usable
contact, or no consent, is a **definite** failure (see section 4), not a retry.

## 3. Idempotency

The key is `Message.ID`. The platform sends a message at most once per success, but can call
`Send` again for the same message after a crash between the send and the state update
(`engagement.go:585-589`) or after a retry of the event. The adapter must pass `Message.ID` to the
provider as its idempotency key (or de-duplicate itself), so the customer is not notified twice.
The provider must honour the key for at least 24 hours (recommended).

## 4. Errors and mapping

The port has no typed error; any non-nil error is a failed send.

| Provider outcome | Adapter returns | Platform behaviour |
|---|---|---|
| Accepted (2xx) | `nil` | Message marked `completed` with the send time |
| Transient: unreachable, timeout, 5xx, 429 | non-nil error | Failure counted; below `MaxSendAttempts` (3, `domain.go:278`) the error is returned and the event retried; at the ceiling the message becomes `failed` and the event is acknowledged for an operator (`engagement.go:585-604`) |
| Definite: invalid address, no consent, blocked recipient | non-nil error | Same path today: retried until the ceiling, then `failed`. A typed error that fails at once is a follow-up (section 11) |

An adapter's error may carry the resolved contact, so the use case does not log it
(`engagement.go:599-600`). The **adapter** logs its own cause, redacted: message id, type,
provider status code, never the address, phone number, subject or content.

## 5. Timeouts and retries

- Adapter deadline per `Send`: recommended 10 s, from configuration. The consumer's message
  timeout is 30 s (`usecase.ConsumerMessageTimeout`, `services/customer-engagement/internal/usecase/engagement.go:41`, for the order queue; `services/customer-engagement/cmd/server/main.go:243` for the bill queue).
- Retries are made by the platform: the shared consumer redelivers the event, three attempts in all
  (`domain.go:276-278`, `cmd/server/main.go:297-305`). The adapter does not retry inside `Send` beyond
  its deadline.

## 6. Authentication and authorization

Not implemented today. A real adapter authenticates with the provider's API key or OAuth 2.0
client credentials from the secret store (`docs/PRODUCTION_SECRETS.md`); rotation without a
restart is expected. The sender identity (domain, number) is configured and verified at the
provider.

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
(`log.go:12-14`).

## 10. Test double and contract test

The mock `Log` writes `notification sent` with channel, message id, type, customer id and order id
(or, for a bill message, bill id) to the log and returns nil (`log.go:23-28`, log call at `:25-26`). It logs neither subject nor content. Use only in tests
and staging.

A real adapter must pass a contract test, run against the mock and, in staging, against the
provider's sandbox:

1. `Send` of a valid message returns nil.
2. `Send` twice with the same `Message.ID` delivers once (provider sandbox shows one message).
3. With the provider unreachable or slower than the deadline `Send` returns a non-nil error within
   the deadline.
4. A customer with no contact returns a non-nil error and logs no personal data.
5. The captured log output of any call contains none of: subject, content, address, phone number.
6. A cancelled context makes `Send` return promptly.
7. A bill message (`Type` `billIssued`, `BillID` set, `OrderID` empty) is accepted and de-duplicated
   by `Message.ID` exactly like an order message; its content (amounts included) is not logged.

## 11. Not implemented by the current mock

- Any delivery: it only logs, and cannot fail, so the failure path (`RecordSendFailure`, the
  `failed` state) is tested only with other doubles.
- Receiver resolution, channel preference and consent: no contact is looked up.
- A channel choice: `ChannelType` is fixed to `ChannelLog` (`domain.go:344`, `:397`) and shown to clients as
  `messageType` (field `MessageType`, `services/customer-engagement/internal/adapter/handler/dto.go:44`). Real channels need a per-customer value.
- Authentication, deadlines (it ignores the context), rate limiting.
- A delivery id and delivery status callbacks (delivered, bounced): `Send` returns only an error.
- Typed definite failures that skip the retries.
- Templates and localisation: the text is built in `NewMessage`, English only.
- Refusal to run in production: the channel is constructed directly in
  `cmd/server/main.go:217`. Real channel work is `gap-025-customer-engagement-real-channel`.
