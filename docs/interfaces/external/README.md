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
| Attachment storage (external object store of S3 attachments) | `AttachmentStore` in `services/party-management/internal/domain/attachment_store.go` | mock `services/party-management/internal/infrastructure/attachmentstore/attachmentstore.go` (logs the type only; with `APP_ENV=production` the refusing store runs unless `PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK=true`) | [attachment-storage.md](attachment-storage.md) |

Other pending work that changes a contract here: a real credit bureau adapter behind `Bureau` and `gap-025-customer-engagement-real-channel` (a real e-mail or SMS
channel). When one of them lands it updates the contract's "Not implemented by the current mock"
section.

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
