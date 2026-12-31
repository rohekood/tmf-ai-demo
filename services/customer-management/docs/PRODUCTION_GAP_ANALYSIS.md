This document evaluates the current implementation against TM Forum Open API **domain models**. Note that per architectural decision, this system implements an **asynchronous-only** interface via RabbitMQ and does not follow TMF REST transport specifications.

## 1. Domain Coverage (TMF Gap Analysis)

### TMF632 Party Management
| Feature | Status | Missing Details |
| :--- | :--- | :--- |
| **Identification** | 🟢 Implemented | Supported via `Identification` sub-resource. |
| **Contact Mediums** | 🟢 Implemented | Structured physical addresses supported. |
| **Related Party** | 🟢 Implemented | Linkages between parties supported. |
| **Characteristics** | 🟢 Implemented | Dynamic key-value attributes supported. |
| **Role Management** | ⚪ Out of Scope | TMF669 Party Role Management is a separate domain. |

### TMF629 Customer Management
| Feature | Status | Missing Details |
| :--- | :--- | :--- |
| **Characteristics** | 🟢 Implemented | Segment-specific attributes supported. |
| **Tax Exemption** | 🟢 Implemented | Managing tax certificates supported. |
| **Consent & Privacy** | 🟢 Implemented | Privacy consents supported. |
| **Account Financials** | 🟡 Partial | Customer Account exists, but Payment Methods and Balance are future work. |

---

## 2. Production Readiness Assessment

### Technical Infrastructure
### Technical Infrastructure
- **Audit Logging**: 🟡 Partial. Basic audit fields created, but full audit trail service is future work.
- **Observability**: 🟢 Implemented. Prometheus Metrics (`/metrics`) and OpenTelemetry Tracing.
- **Resilience**: **Partial**. DLQ configured, but Circuit Breakers/Rate Limiting are future work.

### Security & Compliance
- **AuthN/AuthZ**: 🟡 Partial. `JWTMiddleware` (`internal/transport/rabbitmq/middleware.go`) only requires a non-empty `Authorization` header on the RabbitMQ consumers; it does not verify the token's signature, expiry or claims, and nothing authorises by role or scope. The BFF validates the JWT on its HTTP and WebSocket routes. Roles, scopes and service-side enforcement: `gap-010-jwt-roles-scopes-authorization`, `gap-010-backend-scope-enforcement`.
  - Unauthenticated saga commands: `cmd.party.finalize_deletion`, `cmd.party.cancel_deletion` and `cmd.party.initiate_deletion` (sent by customer-management through its outbox) are exempt from the bearer check in party-management (`bearerRequired`), because the outbox stores no token (GAP-012) and a customer's erasure leaves no user in any outbox row. A bearer check would not help anyway: `JWTMiddleware` only requires a non-empty header, so any publisher could forge one. The broker has one guest user with `.*` rights shared by all services, so anyone able to publish to `customer.events` or `tmf.party` can start the erasure of a party that has no active customer (no pre-check runs; the saga's `evt.party.deletion_initiated` check only cancels when an active customer exists). The real control is origin: per-service broker users so that only customer-management can publish these keys (`raise-gitops-per-service-broker-users`), plus the claims-based authorisation of `gap-010-backend-scope-enforcement`. Until then this is an accepted risk.
- **PII Protection**: 🟡 Partial. PII is isolated in specific tables but not encrypted at rest.
- **API Versioning**: **Not Applicable**. Versioning is handled via message types/routing keys.

---

## 3. Recommended Use Cases to Implement

### Immediate Priority
1. **Customer Privacy Management**: Add fields for marketing opt-ins and data processing consent.
2. **Detailed Party Identification**: Implement sub-resources for official identity documents.
3. **Structured Logging & Tracing**: Inject Correlation IDs into all RabbitMQ messages for distributed tracing.

### Strategic Priority
1. **Multi-tenancy Support**: Allow the system to serve multiple commercial brands or regions.
2. **Customer Characteristics**: Enable dynamic extensions to avoid frequent DB schema migrations.
3. **Related Party Orchestration**: Implement complex B2B hierarchies.
