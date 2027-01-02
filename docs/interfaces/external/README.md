# External systems: provider contracts

This platform is a production solution. The operations support systems (OSS) and third-party
services around it are **external**: they are built, run and owned outside this repository. Each is
reached through a **port**, a Go interface in a service's `internal/core/ports`, so a real adapter
can replace the mock without touching the use cases (dependency direction:
`docs/ARCHITECTURE.md` section 2.2).

A provider contract is the document a provider team (or an adapter author) builds against. It says
what the platform calls, what it sends, what it expects back, and what a failure must look like.
It is derived from the port and from what the use case does with the answer, not invented.

**Mocks are for tests and staging only.** Every mock adapter named below is a test double. A
production deployment must run a real adapter. Refusing to start with a mock in production is the
job of the tasks listed in the index, not something the mocks do today.

## Index

| External system | Port (consumer) | Adapter today | Contract |
|---|---|---|---|
| Network management system (NMS) | `Network`, `ServiceTester` in `services/service-activation/internal/core/ports/ports.go` | mock `services/service-activation/internal/adapter/nms/mock.go` | [nms.md](nms.md) |
| Notification channel (e-mail, SMS) | `Channel` in `services/customer-engagement/internal/core/ports/ports.go` | mock `services/customer-engagement/internal/adapter/channel/log.go` (logs a redacted line) | [notification-channel.md](notification-channel.md) |
| Credit bureau | `Bureau` in `services/credit-check/internal/core/ports/ports.go` | stand-in `services/credit-check/internal/adapter/bureau/standin/standin.go` (answers from Credit Check's own history; refused with `APP_ENV=production` unless `CREDIT_BUREAU_ALLOW_STANDIN=true`) | [credit-bureau.md](credit-bureau.md) |
| Payment gateway | `Gateway` in `services/account-payment/internal/core/ports/ports.go` | mock `services/account-payment/internal/adapter/gateway/mock.go` (in-process; refused with `APP_ENV=production` unless `GATEWAY_ALLOW_MOCK=true`) | [payment-gateway.md](payment-gateway.md) |
| GIS (address and coverage) | `GIS` in `services/geo-address/internal/core/ports/ports.go` | stand-in `services/geo-address/internal/adapter/gis/standin.go` (footprint rules and the `gazetteer_ranges` table; refused with `APP_ENV=production` unless `GEO_GIS_ALLOW_STANDIN=true`) | [gis.md](gis.md) |
| Field workforce management (WFM) | `Workforce` in `services/appointment/internal/core/ports/ports.go` | stand-in `services/appointment/internal/adapter/workforce/standin/standin.go` (the service's own technician tables; refused with `APP_ENV=production` unless `APPOINTMENT_WFM_ALLOW_STANDIN=true`) | [wfm.md](wfm.md) |
| Network inventory of record | `Inventory` in `services/resource-allocation/internal/core/ports/ports.go` | stand-in `services/resource-allocation/internal/adapter/inventory/standin/standin.go` (the service's own `pool_items` table, seeded only on request; refused with `APP_ENV=production` unless `RESOURCE_INVENTORY_ALLOW_STANDIN=true`) | [network-inventory.md](network-inventory.md) |
| Identity provider (Auth0) | the access-token claim `https://tmf.rohekood.com/customer_id` that `pkg/apiauth` reads | dev-auth issuer `services/self-service/bff/internal/devissuer` (test double, never deployed); the Login Action `identity/auth0/actions/customer-id-claim.js` is the versioned production artefact | [identity-provider.md](identity-provider.md) |
| Recommendation ranking model | `Ranker` in `services/recommendation/internal/core/ports/ports.go` | rule-order default and mock `services/recommendation/internal/adapter/ranker/ranker.go` (mock refused with `APP_ENV=production` unless `RECOMMENDATION_RANKER_ALLOW_MOCK=true`); HTTP adapter in the same file, off by default | [recommendation-ranker.md](recommendation-ranker.md) |

Other pending work that changes a contract here: a real credit bureau adapter behind `Bureau` and `gap-025-customer-engagement-real-channel` (a real e-mail or SMS
channel). When one of them lands it updates the contract's "Not implemented by the current mock"
section.

## Erasure at the provider

An erasure of a customer (`evt.customer.deleted`, `docs/architecture/PERSONAL_DATA.md` section 4)
that only rewrites the platform's databases leaves the person's data at the providers. Every contract
above therefore has an **erasure operation**, or says in its own words why it has none. Decided by the
owner on 2026-12-28 (question 3 of `real-gdpr-erasure-contract`): an erasure sends a delete request to
every external provider **by default**; failures are retried and reported. There is no opt-in flag. The
only switch is the choice of adapter: a mock or stand-in has nothing at a provider to delete and
completes at once.

| Provider | Erasure operation | Called by | Provider reference sent | Contract section |
|---|---|---|---|---|
| Payment vault (gateway) | `DeletePaymentMethod`: delete the vaulted method for a token | account-payment, on `payment_methods` erasure | the payment method token | [payment-gateway.md section 2.5](payment-gateway.md) |
| Identity provider (Auth0) | `DeleteUser`: delete the tenant user of the customer (Management API) | customer-management, before its delete transaction resolves the user | the Auth0 user id | [identity-provider.md section 2.4](identity-provider.md) |
| Notification channel | `Erase` for an adapter whose provider has a delete or suppression API; **none** for SMTP (retention at the provider) | customer-engagement | the receiver address, only if the adapter has an API | [notification-channel.md section 2.3](notification-channel.md) |
| Credit bureau | **none** by default (the bureau is its own controller and keeps its enquiry record); `Forget` only if the agency offers a subject deletion | credit-check | the bureau's own subject reference, only if `Forget` exists | [credit-bureau.md section 2.3](credit-bureau.md) |

These rules are common to the four; each contract states what is specific to its provider.

1. **One durable task per provider reference.** The erase transaction of the calling service writes a
   provider erasure task (its own table: provider, the provider's reference, state, attempts, next
   attempt) and removes the personal data in the same transaction. The task holds **only the
   provider's opaque reference** (a token, a user id), never a name, address or customer id, and is
   deleted when the provider has answered. The network call is **never** made inside the erase
   transaction: a provider outage must not stop the platform's own erasure, and a held connection must
   not wait for a provider. Rejected: calling the provider first and erasing after (a provider outage
   would block the erasure), and keeping the reference only in memory (lost on a restart).
   Resolving a reference that needs personal data (the Auth0 user id is found by customer id or e-mail,
   a notification address comes from Customer Management) happens **before** the erase transaction,
   while the data still exists, and only the resolved reference is persisted in the task.
2. **Outcomes.** `deleted` (the provider confirmed), `nothing_found` (the provider has no such
   reference: a `404` or the documented equivalent; a success, so a repeat and a replay after a restore
   work), `retained` (the provider keeps the data by its own legal duty or because it has no deletion
   operation; the contract states what and for how long), and a failure. The first three are
   terminal and successful (the body of `customer-erasure.json` already has these three outcomes).
3. **Failures are retried, never dropped.** A transient failure (no answer, timeout, `429`, `5xx`)
   is retried by the task worker, not by the message consumer: **recommendation** 1 minute,
   doubling with jitter up to 1 hour, **with no attempt ceiling** (the consumer's three redeliveries,
   `pkg/rabbitmq/consumer.go:37`, cover the local erase, not the provider). `Retry-After` is honoured when
   the provider sends one. A definite refusal that retrying cannot fix (`401`, `403`, a malformed
   reference) is **not** retried at once: the task stays pending, an error is logged with the provider
   and the task id (ids only), and an operator fixes the credential or the reference, after which the
   task resumes. Nothing is ever deleted from the task table while the provider has not answered
   with a terminal outcome.
4. **Idempotency.** A delete of an already deleted reference is a success (`nothing_found`), so the
   worker may repeat a request whose answer was lost, and a restore that replays an erasure
   (`PERSONAL_DATA.md` 4.11) asks again. Where the provider takes an idempotency key it is
   `erasure-<customerRef>-<provider>` with `customerRef` the HMAC of 4.5 (never the customer id).
5. **Completion reporting.** Each provider is an **expected confirmer in the completion ledger**
   of Customer Management (`ERASURE_EXPECTED_SERVICES`, 4.10), under the name `provider.payment-vault`,
   `provider.identity`, `provider.notification` and `provider.credit-bureau`. When the last task of
   a provider for the customer reaches a terminal outcome the calling service publishes one
   `evt.privacy.customer.erased` with that `service` name, the outcome (`erased` for `deleted`,
   `nothing_found`, `retained`) and `counts` (for example `{"provider_payment_methods": 2}`), through
   the same outbox or direct-publish rule as its local confirmation. Until then the customer's
   request stays **pending**: `customer_erasures_pending` counts it and the **72 hour alert** fires
   (4.10). A provider that has not confirmed is therefore visible to the operator who answers the
   data subject, and the local confirmation of the service is not held back.
   Rejected: holding back the service's own confirmation until the provider answers (it would hide
   that the local erase is done and change the confirmation rule of 4.10 for every service).
6. **Logs and audit.** Only the task id, provider and outcome are logged; a token is masked
   (`paymenttoken.Mask`), a user id is logged whole only as the provider's opaque id if needed.
7. **Adapters.** The port method is part of the same adapter as the existing calls, selected by the
   same setting (`GATEWAY_PROVIDER`, `NOTIFICATION_CHANNEL`, `CREDIT_BUREAU_PROVIDER`); a mock or
   stand-in answers `deleted` for a reference it knows and `nothing_found` otherwise, and is refused
   in production like today. The contract test of each document gains the erasure cases.

None of these operations is in a port today. The contracts below are what the port methods and the
adapters are built against; the implementing tasks belong to the services named in the table.

## Contract template

Copy this skeleton for a new external system. Every heading is required; write "none" rather than
leaving one out, so a reader can tell "not needed" from "forgotten".

```markdown
# <System> provider contract

Port: <file:line of the Go interface>. Mock: <file:line of the test double>.
Status: mock is for test and staging only.

## 1. Purpose and caller
Who calls, when, and what the platform does with the answer.

## 2. Operations
One subsection per port method: name, when it is called, whether it is idempotent.
Request fields and response fields in tables: name, type, unit, required, constraints
(lengths, ranges, formats such as ISO 8601 or ISO 4217).

## 3. Idempotency
The key, how long it is honoured, and what a repeat must return.

## 4. Errors and mapping
Provider outcome (status code, error code) -> the port's error. State which outcome is definite
(recorded, not retried) and which is transient (retried).

## 5. Timeouts and retries
Per-call timeout, who retries, how many times, backoff, what happens at the ceiling.

## 6. Authentication and authorization
How the platform authenticates, how credentials are provided and rotated.

## 7. Service levels and limits
Availability, latency, throughput, payload limits, rate limits, rate-limit response.

## 8. Versioning
How the contract changes: additive rules, deprecation notice, how a version is selected.

## 9. Personal data
What personal data crosses the boundary, and what the provider may keep.

## 10. Test double and contract test
What the mock does, what it deliberately does not, and the contract test a real adapter must
pass (the same test runs against the mock and, in staging, against the provider's sandbox).

## 11. Not implemented by the current mock
Behaviour the contract requires that the mock does not provide.
```

## Conventions that apply to every contract

- **Context.** Every port call takes a `context.Context`. The adapter must honour cancellation and
  deadlines; the contract's timeout is enforced by the adapter, not assumed from the caller.
- **Errors.** An adapter returns the port's documented error for a definite refusal and any other
  error for "could not ask". The use case decides retry from that distinction alone.
- **Secrets.** Credentials come from configuration and the secret store
  (`docs/PRODUCTION_SECRETS.md`), never from code or logs.
- **Personal data.** Logs carry opaque ids only (customer id, order id).
