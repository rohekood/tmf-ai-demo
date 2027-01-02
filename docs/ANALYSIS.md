# Analysis: New Product Order Flow

## 1. Goal & Scope
> **Scope (decided 2026-12-21, owner answer D to Q1, task `gap-025-order-to-cash-scope`).** The ODA landscape in this document is a real **target** for this repository, not only a vision. `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` (up to Phase 5 checkout) is the **first slice** of it, and the tasks on the board (`task/`) are the **roadmap** for the rest. The component to status/task table in section 2.6 shows where each component stands. Order Management is a real TMF622 service (`gap-002-order-management-step`); the checkout saga keeps its three steps (inventory, payment, order).

To define the end-to-end architecture for the "New Product Order" flow, strictly adhering to **TM Forum Open Digital Architecture (ODA)** standards. This analysis defines the required microservices, their interaction patterns, and the detailed sequence of events from Catalog Browsing to Resource Activation.

## 2. ODA Component Landscape
The solution requires the following ODA software components, organized by domain.

### 2.1 Market & Sales Domain (Commerce)
These components manage the customer's shopping experience and capture the commercial intent.
*   **Product Order Capture & Validation (POCV)** `[TMF C002, TMF622]`:
    *   The central orchestrator for the checkout process.
    *   Aggregates calls to Quote, Eligibility, and Ordering.
*   **Shopping Cart Management** `[TMF663]`: Manages transient customer selection state.
*   **Product Offering Qualification** `[TMF679]`: Checks eligibility (e.g., "Is Fiber available at this address?").
*   **Product Configurator** `[TMF C027]`: Rules engine for validating complex bundle configurations.
*   **Quote Management** `[TMF648]`: Generates formal price quotes for B2B/complex scenarios.
*   **Recommendation Management** `[TMF680]`: Provides up-sell/cross-sell offers (rule-based in the first slice, AI-driven ranking later).
*   **Product Catalog Management** `[TMF620]`: Source of truth for commercial offerings.
*   **Appointment Management** `[TMF646]`: Schedules field technicians during the ordering flow.
*   **Geographic Address Management** `[TMF673]`: Validates service locations.
*   **Promotion Management** `[TMF671]`: Applies campaigns and coupons.
*   **Policy Management** `[TMF644]`: Centralized business rules repository.

### 2.2 Customer Domain
These components manage the relationship and legal binding.
*   **Customer Management** `[TMF629]`: Profile and contact management.
*   **Party Management** `[TMF632]`: Individuals and organizations.
*   **Agreement Management** `[TMF651]`: Manages contracts, terms, and signatures.
*   **Customer Bill Management** `[TMF678]`: Generates billing documents.
*   **Account Management** `[TMF666]`: Manages billing accounts.
*   **Payment Management** `[TMF676]`: Handles payment transactions and gateways.
*   **Communication Management** `[TMF681]`: Sends Email/SMS notifications to customers.
*   **Loyalty Management** `[TMF658]`: Manages rewards/points earning from orders.
*   **Trouble Ticket Management** `[TMF621]`: Handles order fallout (errors/exceptions).
*   **SLA Management** `[TMF623]`: Tracks service level agreements for B2B orders.

### 2.3 Product Domain (Fulfillment Orchestration)
These components translate Commercial Intent into Technical Action.
*   **Product Ordering Management** `[TMF622]`: Master of the Commercial Order lifecycle.
*   **Product Inventory Management** `[TMF637]`: Tracks "what the customer has" (Subscription).

### 2.4 Service Domain (CFS/RFS)
These components manage the logical service instantiation.
*   **Service Catalog Management** `[TMF633]`: Defines CFS and RFS specifications (CFS=Customer Facing Service, RFS=Resource Facing Service).
*   **Service Ordering Management (SOM)** `[TMF641]`: Orchestrates technical service delivery.
*   **Service Inventory Management** `[TMF638]`: Tracks active service instances.
*   **Service Qualification Management** `[TMF645]`: Technical feasibility checks.
*   **Service Test Management** `[TMF653]`: Validates service functioning post-activation.
*   **Service Activation & Configuration** `[TMF640]`: Pushes config to network or NMS.

### 2.5 Resource Domain (Network)
These components manage physical/logical resources.
*   **Resource Catalog Management** `[TMF634]`: Defines physical resource specs (e.g., CPE model, Port type).
*   **Resource Ordering Management (ROM)** `[TMF652]`: Allocates specific resources.
*   **Resource Inventory Management** `[TMF639]`: Tracks installed assets (Sim Card, Router).
*   **Resource Pool Management** `[TMF685]`: Manages IP pools, VLANs, etc.
*   **Work Force Management** `[TMF697]`: Manages field work orders (installation).

### 2.6 Implementation status per component
First slice = existing services and mocks; roadmap = board tasks (ids below are `task/<id>.json`). Grouped components share one first-slice task and may be split later.

| Component | Status / board task |
| :--- | :--- |
| Product Order Capture & Validation (TMF622 capture, C002) | Exists: `services/pocv` (checkout saga) |
| Shopping Cart Management (TMF663) | Exists: `services/shopping-cart` |
| Product Offering Qualification (TMF679) | Exists: `services/qualification` |
| Product Catalog Management (TMF620) | Exists: `services/product-catalog-management` |
| Customer Management (TMF629), Party Management (TMF632) | Exists: `services/customer-management`, `services/party-management` |
| Product Ordering Management (TMF622) | Exists: `services/order-management` (real TMF622 service: the saga's third step `cmd.order.management.create` stores the order, a cancel handler compensates a late creation after a saga timeout; the service order's state is recorded as the order's `fulfilment` and announced by `evt.order.management.fulfilment.changed`; compose only, chart and cluster deployment: `gap-002-order-management-chart`; the saga keeps its three steps) A customer, or an operator for a customer, ends a product with `POST productOrder` (`action: delete`, `product.id`; scopes `order:create` / `order:create:any`; ownership checked against Product Inventory, foreign or unknown product the same 404; one termination per product; the sale must be at the end of its fulfilment, else 409): the order is stored `completed` with kind `termination` and `evt.order.management.termination.requested` is published, which takes the product down in Product Inventory, Order Decomposition (service order of delete items, Service Ordering, Service Activation, resource release, Service Inventory) and Billing Invoicing; the customer gets a pro-rata credit for the unused days of the period already started, on the next bill (owner decision 2026-12-28; built in Billing Invoicing, `real-product-termination-refund-policy`; `real-product-termination-order`, `services/order-management/docs/ARCHITECTURE.md` s.1.7) |
| Pricing, Promotion Management (TMF671, campaigns), tax | Exists: `services/pricing` (event-fed replicas of catalog prices, customer tiers and campaigns; tier discounts, campaigns and VAT; answers `evt.cart.session.updated` with a versioned `cmd.cart.price.update`; chart `releases/charts/pricing`; the cart uses it with `CART_PRICING_SOURCE=pricing`, the compose default; also prices usage for Rating: `POST /tmf-api/pricing/v1/usagePrice`, scope `usage:price`, flat per-unit usage prices replicated from the catalog's `usage` prices, tier and campaigns and VAT applied once to the whole quantity, contract `docs/interfaces/pricing-usage-price.json`; needs `AUTH_ISSUER_URL`/`AUTH_AUDIENCE` set, else it answers 503; tiered or per-block usage prices are not modelled by the catalog). The producing promotion service for `evt.campaign.*` does not exist yet: planned `services/promotion`, design `docs/design/05_promotion_campaign_flow.md`, contract `docs/interfaces/promotion.json` |
| Geographic Address Management (TMF673), Service Qualification (TMF645) | Exists, third slice: `services/geo-address` (rule-based TMF673 address validation and retrieval, TMF645 technical feasibility check, and the `query.gis.geography.check` answer qualification sends, so qualification is unchanged; the compose default, `mock-gis` stays available under `--profile mock-gis` and in its chart). **Persistent address register**: valid addresses are stored once in Postgres (`tmf_geo_address_db`, `DB_URL`, migrations at start, audited) and the address id is a random UUID, one-way and shared by all replicas; sealed ids issued earlier still resolve (registered on read, needs `GEO_ADDRESS_ID_KEY`; retirement: `gap-025-geo-address-legacy-id-retire`); the service refuses to run next to mock-gis. **Gazetteer**: street-level coverage (whole street or house-number range, odd/even side) gives each served street its zone and technology; an address it lacks keeps `ZONE_A`/`GPON` (or is out of footprint with `GEO_GAZETTEER_STRICT=true`); loaded with `scripts/seed/seed-gazetteer.sh`, the qualification reply shape is unchanged. **Stored checks**: every TMF645 check and TMF673 validation the REST API answers is stored (random UUID ids, hrefs, `GET`, a paged list of checks filtered by `serviceSpecification.id` and `qualificationResult`), and feasibility is per specification through `GEO_SPEC_TECHNOLOGIES` (a specification needs one of its technologies at the address, else `TECHNOLOGY_UNAVAILABLE`; unlisted: no requirement); the RabbitMQ reply shape is unchanged. **Partial validation**: a well-formed address without the house number a gazetteer street needs (the street has only number ranges) is `partial` (`validationMissing`), is not registered, and with `provideAlternative: true` lists up to 5 candidates (`alternateGeographicAddress`, lowest number per range, ascending, no ids until the client submits its pick); stored and served by `GET` like the others. Not yet: retention of the register and of the stored checks and validations (`gap-025-geo-address-register-retention`); compose only, chart and cluster deployment including the database: `gap-025-geo-address-chart`; API auth: `gap-025-geo-address-api-auth`; the INVALID_ADDRESS reason in qualification: `gap-025-qualification-gis-reason` |
| Mock billing (payment step of the saga) | Exists as mock (`mock-billing`), opt-in since `services/account-payment` answers the saga's payment commands (compose profile `mock-billing` with `SAGA_PAYMENT_CONSUMER=false` on account-payment); deployable in compose (`docker compose --profile mock-billing up mock-billing`, built from `services/pocv` with `CMD_PATH`; charts in `releases/charts/mock-billing`, off by default in the umbrella); real service in `gap-025-account-and-payment-management` |
| Resource Inventory (TMF639) | `mock-inventory` is retired (`gap-025-resource-inventory-followups`): `services/resource-allocation` answers the qualification capacity query from the `RS_PORT` pool (`free` of the whole pool, no location: `services/resource-allocation/docs/ARCHITECTURE.md` s.11; the checkout saga's `cmd.inventory.resource.reserve`/`.release` are answered by `services/resource-allocation` since `gap-025-checkout-capacity-hold`: a capacity check of the access pools, no hold, `docs/design/04_order_capture_saga.md` s.2a); the per-RFS allocation is real (`services/resource-allocation`, requested by Service Ordering after checkout), the Resource Inventory exists as a first slice: `services/resource-inventory` (consumes `evt.resource.order.completed` and `.cancelled` from `q.resource.inventory` (bound to `ex.domain.resource`, dead-letter chain `q.resource.inventory.dlx`/`.dlq`); a completed resource order records one TMF639 Resource in state `reserved` per `add` item (the port, VLAN id or ONT it holds), idempotent on resource order id and item id by a database unique key, a cancelled one retires them (idempotent, and a cancellation that overtakes its completion stays retired); read-only TMF639 REST API `GET resource` (`lifecycleState`, `resourceSpecification.id`, `name`, `externalId` filters, `offset`/`limit` <= 500, `X-Total-Count`) and `GET resource/{id}` over PostgreSQL; compose only (port 8101), chart and gitops mirror of the topology: `gap-025-resource-inventory-chart`; the read API needs an operator's bearer token (`pkg/apiauth`, scope `resource:read:any`, no customer variant, 401/403 otherwise; the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`; chart env: `gap-025-resource-inventory-api-auth-chart-env`); a passed activation (`evt.service.activation.completed` from `q.resource.inventory.activation`, bound to `ex.domain.service`) puts the resources whose `externalId` is the activation's (`<service order id>:<item id>`) in state `inService`, idempotently and whatever the order of the two events; a failed service order's cancellation retires them (`gap-025-resource-inventory-lifecycle`)) |
| Product Configurator (C027), Policy Management (TMF644) | Exists, first slice: `services/product-configurator` (`POST checkProductConfiguration` validates a bundle configuration, a list of offering ids with quantities, against the catalog (offerings read over `query.catalog.offering.list` and `query.catalog.category.list`, nothing cached) and the Active policies of a TMF644-style policy repository in PostgreSQL (`tmf_configurator_db`; `GET/POST/PATCH/DELETE /tmf-api/policyManagement/v4/policy`); rule types `requires` (dependency), `excludes` (incompatibility) and `maxQuantity`, selecting offerings by name/id or category; an unknown or unavailable offering is a violation too; an invalid configuration is a 200 with `state: invalid` and `violation[]` (code, message, policy), a catalog that cannot be read is 502, never valid; three demo policies over the catalog seed (router needs an access line, Fiber 1000 excludes Fiber 500 Installed, one device); no queue, no event; compose only (port 8099); contract for the cart documented in the service docs; the cart does not call it yet: `gap-025-cart-calls-configurator`; chart and cluster deployment: `gap-025-configurator-chart`; auth: `gap-025-configurator-api-auth`; promotion rules stay with Pricing campaigns) |
| Quote Management (TMF648), Quote (Sales) | Exists, first slice: `services/quote` (consumes `evt.cart.session.priced` into a priced-cart replica; `POST` creates a TMF648 Quote from it with a validity window (`QUOTE_VALIDITY`, default 720h), `PATCH {state: accepted}` accepts it idempotently, an unaccepted quote past its validity reads as `cancelled` and cannot be accepted (409); compose only, chart and cluster deployment: `gap-025-quote-chart`; no order handover event, replica pruning or quote-side recalculation yet: `gap-025-quote-management-followups`) |
| Credit Check (Sales) | Exists, first slice: `services/credit-check` (deterministic rules on a credit history it owns in its own database, looked up by customer id; `cmd.credit.check.assess` request-reply, called by the BFF checkout as a fail-closed pre-check before `cmd.order.checkout.submit`; chart disabled by default). Cluster deployment: `raise-gitops-credit-check-deployment-items` |
| Recommendation Management (TMF680) | Exists, first slice: `services/recommendation` (stateless and read-only: `POST queryProductRecommendation` returns rule-based offers for a customer, computed per request from the catalog and customer over the existing RPC queries (`query.catalog.offering.list`, `query.catalog.category.list`, `query.customer.get`) and the customer's products from product-inventory's REST API; rules: next-tier or (Premium/VIP) top-tier up-sell, device cross-sell for an access holder without a device, starter access for a customer with no access product; no queue of its own; compose only (port 8093), chart and cluster deployment: `gap-025-recommendation-chart`; BFF and UI integration: `gap-025-recommendation-bff-integration`; catalog read cached 30s by default; unpriced/currency-less offerings never recommended; AI ranking: `gap-025-recommendation-ai-ranking`, `queryServiceRecommendation`: deliberately not built, decision in the service's ARCHITECTURE s.8, auth: `gap-025-recommendation-api-auth`) |
| Appointment Management (TMF646), Work Force Management (TMF697) | Exists, first slice: `services/appointment` (TMF646 `searchTimeSlot` and `appointment`, TMF697 `workOrder` over PostgreSQL; slots are a calendar rule (weekdays, four 2h windows from 08:00 UTC, 14 days) narrowed per technician by weekly shifts (UTC) and coverage areas (city, postcode or `*`; searches and bookings may name `relatedPlace.city`/`postcode`, the opaque `placeId` is never resolved), two seeded technicians (Mon-Fri 08-16, everywhere), an admin API `/tmf-api/workOrderManagement/v4/technician` (extension, not TMF, scope `technician:manage:any`) to manage them; booking inserts the appointment and its installation work order together, a technician is never booked twice in a slot (partial unique index over the live appointments, 409 for the loser); `PATCH {state: completed}` on the work order completes it and its appointment; `PATCH appointment {status: cancelled}` cancels it and its work order and frees the slot, `PATCH appointment {validFor}` reschedules it (same ids, only while the work order is not started); `evt.appointment.booked`, `evt.workorder.created`, `evt.workorder.completed`, `evt.appointment.cancelled`, `evt.workorder.cancelled`, `evt.appointment.rescheduled`, `evt.workorder.rescheduled`, `evt.workorder.assigned` and `evt.appointment.reassigned` through the transactional outbox to `ex.domain.workforce`, `q.workforce.completed` bound to the completion; compose only (port 8092), chart: `gap-025-appointment-chart`; the BFF/UI offers and books a slot on the order confirmation page and Order Management records the completed work order as the order's installation: `gap-025-appointment-order-integration` (release on order cancel, reschedule and activation gating: its followups); REST API behind a bearer JWT (`pkg/apiauth`, `gap-025-appointment-api-auth`): a customer token (`appointment:read`, `appointment:update` and the customer claim) sees, cancels and reschedules only its own appointments (another customer's is a 404), booking needs `appointment:create:any` (a calling service), and only an operator or the field role (`workorder:update:any`) can PATCH a work order, the audit user is the token's subject; the BFF's own token for it: `gap-025-appointment-bff-client-credentials`; `PATCH workOrder {relatedParty: [{role: technician}]}` reassigns an acknowledged work order and its appointment to a technician on shift covering the appointment's place (409 otherwise or when a booking took the slot first), with `evt.workorder.assigned` and `evt.appointment.reassigned`) |
| Agreement Management (TMF651) | Exists, first slice: `services/agreement` (consumes `evt.order.management.completed` and stores one customer agreement per product order (standard terms, validity `AGREEMENT_VALIDITY` default 720h, signature state `awaiting`), idempotent on the order id; TMF651 REST API: list/get with `engagedParty.id` and `productOrder.id` filters and `PATCH agreementAuthorization` to sign or decline once; compose only, chart and cluster deployment: `gap-025-agreement-chart`; API unauthenticated until `gap-025-agreement-read-api-auth`; no versions, per-offering terms or AgreementSpecification yet) |
| Account Management (TMF666), Payment Management (TMF676), Payment Capture | Exists, first slice: `services/account-payment` (TMF666 billing account created with a `POST` or, idempotently per customer id, by consuming `evt.customer.created` (`customer.events` -> `q.account.payment`, dead-letter chain `q.account.payment.dlx`/`.dlq`), and read per customer, one per customer (a second `POST` is 409); TMF676 payment capture against an in-process mock gateway (captures up to 1000.00, declines above or for payment method `pm-declined`), with a required `Idempotency-Key`: same key and body return the stored payment (200, `Idempotent-Replayed`), same key with another body is 422; compose only (port 8089), chart and cluster deployment: `gap-025-account-payment-chart`; API unauthenticated until `gap-025-account-payment-api-auth`; the saga's payment step is answered by this service over RabbitMQ (`cmd.payment.transaction.authorize` / `cmd.payment.void` from `ex.domain.order` on `q.account.payment.saga`, saga id as idempotency key, void of a captured payment, a late authorise after a void declined; `gap-025-account-payment-saga-payment-step`), `mock-billing` being opt-in (compose profile `mock-billing`); no refund of settled payments, REST void or payment-method resource yet) |
| Rating (Billing) | Exists, first slice: `services/rating` (consumes `evt.order.management.completed` from `q.rating`; one recurring and one one-time (install fee, a separate line with its own VAT) charge record per priced order item on the customer's billing account (one account per customer: `billingAccount.id` is the customer id), taken from the `itemPrice` entries Pricing priced (unit price, VAT rate from the catalog tax category, fee net and tax: Rating prices nothing itself), amounts in cents; an order is rated whole or is dead-lettered; idempotent per (order, item, type) by a database unique key and `ON CONFLICT DO NOTHING`; read API TMF678 `appliedCustomerBillingRate?billingAccount.id=` over PostgreSQL; publishes `evt.billing.charge.created` to `ex.domain.billing` once per stored charge through a transactional outbox (`gap-025-rating-charge-created-event`: none for a skipped redelivery or free usage; contract `docs/interfaces/billing.json`; no consumer queue is bound yet, Billing and Invoicing still reads the API); compose only (port 8098), chart: `gap-025-rating-chart`; API behind a bearer token (`pkg/apiauth`; `charge:read` for a customer's own charges (billing account = customer id), `charge:read:any` for operators and for Billing and Invoicing, which reads it with a client-credentials token; a customer naming another account is `403`, another's charge `404`; the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`); usage rating (TMF635): `gap-025-rating-usage`; quote-started orders are rated like cart-started ones (the quote carries Pricing's per-item VAT rate; a quote without a known rate is dead-lettered, never rated at 0%); whether the fee is per unit or per line and its collection before bills exist: `gap-008-onetime-fee-payment`) |
| Customer Bill Management (TMF678), Invoicing | Exists, first slice: `services/billing-invoicing` (on-demand bill run `POST .../customerBillManagement/v4/billRun` per billing account (the id Rating puts on charges: the customer id) and calendar month; pulls the account's charges from Rating's `appliedCustomerBillingRate` API and bills those on no bill yet, rated before the end of the period, into a TMF678 `CustomerBill` per currency: a line per charge, the one-time install fee a separate line with its own VAT, the VAT rate being Rating's per-charge rate from the catalog tax category (an unknown rate is held back and reported, never billed at a guess), `taxItem` per rate; idempotent per (account, period) and a charge on exactly one bill (per-account advisory lock, unique keys); payments are allocated to the bill (`gap-025-invoicing-payment-allocation`): a bill run reads the customer's payments from Account Payment (`ACCOUNT_PAYMENT_URL`: the account by `relatedParty.id`, then `payment?account.id=`; unreadable is `502 paymentsUnavailable` and bills nothing) and links each order to its checkout payment through the saga id (`evt.order.management.completed` is consumed into `order_sagas`; the checkout payment's `correlatorId` is the saga id), so the recurring lines of an order are prepaid by that payment, oldest line first, with a cent of difference per line written off and recorded as `rounding`, the one-time fee is owed in full, a recurring charge whose order or payment is not known is held back (`orderNotRecorded`, `checkoutPaymentNotFound`) and a later period's charge is billed in full; a later payment that names the bill (TMF676 `paymentItem`) is allocated whole, once per payment id, at the start of a bill run or by `POST .../paymentAllocation` (`billrun:create:any`), reduces `amountDue`/`remainingAmount`, an overpayment being account credit, and moves `CustomerBill.state` (`new`, `partiallyPaid`, `settled`), with `payment[]` and `paidAmount` on the bill (a later payment that Account Payment voids or refunds is taken off its bill again at the next bill run or `paymentAllocation` call, once per payment id, audited: `amountDue` up, state back, a carried credit unwound, `reversed[]` in the answer, `gap-025-invoicing-payment-reversal`; a checkout payment's refund is not reversed on a bill already made); read API `customerBill?billingAccount.id=` over PostgreSQL; publishes `evt.bill.issued` (once per new bill, through the transactional outbox to `ex.domain.billing`, needs `RABBITMQ_URL`; `real-bill-issued-notification`); compose only (port 8103), chart: `gap-025-invoicing-chart`; API behind a bearer token (`pkg/apiauth`; its call to Rating carries a client-credentials token, scope `charge:read:any`, `RATING_CLIENT_ID`/`RATING_CLIENT_SECRET`, a token failure is `502 chargesUnavailable` and bills nothing; `bill:read` for a customer's own bills and credit notes (billing account = customer id), `bill:read:any` for operators, the bill run `billrun:create:any` operators only; a customer naming another account is `403`, another's bill `404`, audit user = token subject; the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`); periodic cycle: `gap-025-invoicing-periodic-run`; dunning (`real-dunning-overdue-bills`; off unless `DUNNING_ENABLED`): an unpaid bill is `overdue` after its date + terms + grace (placeholder settings, owner decision pending), recorded in `bill_dunning` and shown as `dunning` on the bill (TMF678 has no overdue state, `CustomerBill.state` is untouched), with `evt.bill.overdue`, `evt.bill.reminder`, `evt.bill.suspension.requested` and `evt.bill.overdue.resolved` published once per step, no consumer bound yet (`real-dunning-event-consumers`); it never charges and refunds nothing) consumes `evt.order.management.termination.requested` and `evt.order.management.completed` from `q.billing.invoicing` (dead-letter chain `.dlx`/`.dlq`): the ended order items are recorded per billing account and a bill run holds back (reason `productTerminated`) the charges of an ended item rated at or after its termination date; the period already started is credited pro rata for its unused days: a credit note (whole UTC days, the day of the termination counts as used, VAT reversed at the rate of the credited charge, amounts rounded half a cent up) is made when the event is handled or at the next bill run, and the next bill carries it as a negative line (`customerBill` credit lines, read API `creditNote`); a credit worth more than the bill leaves a negative amount due that is kept as account credit and carried, whole and once, onto the next bill of the same currency (`carriedCreditAmount`, `carriedFrom`, `carriedTo`), `evt.bill.issued` publishes `gross` and `amountDue` clamped to 0.00 and what the bill owes the customer as `creditBalance` (Customer Engagement does not read it yet); the refund of an open account credit is `real-product-termination-credit-payout` (not built). White-box limit: Rating records no billing period (it has no billing cycles), so the credited period is derived from the date the charge was rated, one calendar month long, and only the first period is credited (`real-product-termination-refund-policy`, `real-product-termination-credit-followups`) |
| Communication Management (TMF681), Loyalty Management (TMF658) | Exists, first slice: `services/customer-engagement` (consumes `evt.order.management.created`, `.completed`, `.held`, `.cancelled` and `.reviewed` from `q.customer.engagement`; one order-created, -completed, -held, -cancelled or -rejected notification per order and type through a mock log channel that logs ids only (a send refused 3 times leaves the message `failed`; the customer of a held, cancelled or rejected order is the `customerId` those events carry), and loyalty points accrued once per completed order, 1 point per whole currency unit of the recurring amount, gross (VAT included) for a B2C customer and net for a B2B one (the customer's party type, read from Customer Management's `query.customer.get`: Individual is B2C, Organization B2B; an unknown type earns nothing and is dead-lettered, never guessed; operator replay: the consumer's dead-letter hook keeps each dead-lettered completed event in `dead_lettered_completions` with its reason (unclassified customer, unknown VAT, failed customer lookup), and `GET /engagement-api/v1/completedOrderDeadLetter` lists them and `POST .../{orderId}/replay` re-accrues one by order id on the customer's type at replay time, scope `loyalty:replay:any`, once per order even under concurrent replays, refused with the reason while the cause stands), one-time fees excluded, reversed once per order when it is cancelled after completion (the unspent points), with a per-customer ledger `loyaltyTransaction?relatedParty.id=` (newest first, paged) and expiry (`LOYALTY_POINTS_EXPIRY_DAYS`, default never) and a redemption mechanism (point value `LOYALTY_POINT_VALUE`, default 0.01, and the largest share of an order points may pay `LOYALTY_REDEEM_MAX_SHARE`, default 0.5) whose caller, the checkout discount, is `real-loyalty-checkout-redemption` (not on the API); idempotent per order id by database unique keys; read APIs TMF681 `communicationMessage?receiver.id=` and TMF658 `loyaltyAccount?relatedParty.id=` over PostgreSQL; compose only (port 8094), chart and gitops mirror of the queue: `gap-025-customer-engagement-chart`; API behind a bearer token (`pkg/apiauth`; `communication:read` / `loyalty:read` for a customer's own records, `communication:read:any` / `loyalty:read:any` for operators; a customer asking for another customer's id is `403`, another's record `404`; the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`); UI/BFF: `gap-025-customer-engagement-bff-ui`; e-mail channel (`gap-025-customer-engagement-real-channel`): `NOTIFICATION_CHANNEL=smtp` sends each message over SMTP (provider-neutral: STARTTLS, PLAIN auth from `SMTP_*`, `Message.ID` as the `Message-ID` header), resolving the customer's address from Customer Management at send time (`query.customer.get` with `contact: email`, opt-in) and storing or logging it nowhere; the send is at most once across a crash (the message is claimed `inProgress` and committed before the provider is called, settled after; an unsettled claim is sent by no event and by an operator's resend only once it is 5 minutes old), default stays the log channel; compose smoke done (`gap-025-customer-engagement-smtp-compose-smoke`: profile `mail-catcher`, Mailpit by digest, one order gave one caught e-mail, no address in the service logs or `communication_messages`); not deployed yet: chart and Secret `gap-025-customer-engagement-smtp-chart`, provider and sender identity `real-channel-provider-selection`; operator re-send: `POST .../communicationMessage/{id}/resend` (scope `communication:resend:any`; a `failed` or `initial` message is sent once more under a row lock so concurrent resends send once, attempts reset, a completed one is a `200` no-op, `409` while another resend holds it, `502` when the channel refuses it; `gap-025-customer-engagement-resend`); appointment notifications (`gap-025-customer-engagement-appointment-notifications`; off unless `ENGAGEMENT_APPOINTMENT_QUEUE` names the queue): consumes `evt.appointment.booked` and `evt.workorder.completed` from `q.customer.engagement.appointments` (bound to `ex.domain.workforce`, dead-letter chain `.dlx`/`.dlq`) and sends one appointment-booked and one appointment-completed message per appointment (`UNIQUE (appointment_id, type)`, the appointment not the order being the subject, as an order can be rebooked; the customer is the booking's `customerId`, for a completion that of the booking message, else of the order's messages, and an event with no findable customer is logged and dropped; reschedule and cancel notices are not sent), topology in tmf-gitops: `raise-gitops-customer-engagement-appointment-topology`; bill notification: consumes `evt.bill.issued` from `q.customer.engagement.bills` (dead-letter chain `.dlx`/`.dlq`) and sends one bill-issued message per bill through the same log channel: one record per bill (`UNIQUE (bill_id, type)`), while the send is at-least-once and a real provider deduplicates by `Message.ID`, `real-bill-issued-notification`) |
| Trouble Ticket Management (TMF621), fallout | Exists, first slice: `services/assurance` (consumes `evt.service.order.state.changed` (state `failed`) from `q.assurance.service` and `evt.order.management.held` from `q.assurance.order`, each with a dead-letter chain, and opens one TMF621 ticket per failed service order (major, fulfilment fallout) and per held order (minor, credit review), idempotent on a source key; TMF621 REST API over PostgreSQL to work them (acknowledged, inProgress, resolved, closed, cancelled; a resolved ticket is never reopened); resolving a ticket publishes `evt.troubleticket.resolved` (and opening `evt.troubleticket.created`) through the transactional outbox to `ex.domain.assurance`, once per ticket; compose only (port 8097), chart and gitops mirror of the topology: `gap-025-assurance-chart`; REST API behind bearer-token auth (`pkg/apiauth`, `gap-025-assurance-api-auth`: the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`, every path but the probes needs a token, operators only: `troubleticket:read:any`, `troubleticket:create:any`, `troubleticket:update:any`, audit user = token subject); resuming the process is not done by Assurance: a held order is resumed by Order Management, which consumes `evt.troubleticket.resolved` from its own queue `q.order.management.assurance` (dead-letter chain, `gap-025-assurance-resume-held-order`): an `orderHeld` ticket resolved with `resolutionCode` `approved` or `rejected` applies the credit review once through the review use case (idempotent per order, an order already reviewed or cancelled is a no-op, audit user `system.order-management`), any other ticket or code changes nothing and an invalid event is dead-lettered; a failed service order is resumed by Service Ordering, which consumes it from its own queue `q.service.ordering.assurance` (dead-letter chain, `gap-025-assurance-resume-failed-service-order`): a `serviceOrderFailed` ticket resolved with `resolutionCode` exactly `retry` places a new service order with the failed one's items under `externalId` `<orderId>:retry:<ticketId>` (idempotent per ticket; Order Management follows it by `orderId`, and a retry supersedes the recorded fallout), any other code retries nothing |
| SLA Management (TMF623), SLA clock and breach event | Exists, ticket level: `services/assurance` gives every ticket a due date (TMF621 `expectedResolutionDate`) from a rule table by severity and ticket type (the default durations, critical 4h, major 8h, minor 72h, fulfilment fallout 4h, credit review 24h, are placeholders chosen by the implementation because the docs give none, to be replaced by the owner through `ASSURANCE_SLA_RULES`) and a replica safe monitor (`ASSURANCE_SLA_INTERVAL`, row lock, SKIP LOCKED) marks an open ticket past its due date breached once and publishes `evt.troubleticket.sla.breached` through the outbox to `ex.domain.assurance` (a resolved, closed or cancelled ticket never breaches; a breach changes no status, notifies and escalates nothing; no TMF623 REST resource, the rules are configuration); the B2B order level clock (`gap-025-assurance-b2b-order-sla`): the order events carry no B2B marker, so `services/assurance` asks Customer Management (`query.customer.get`, party type Organization is B2B, Individual is B2C, the rule Customer Engagement applies; an unknown customer or party type is dead-lettered, never guessed) when an order is placed (`evt.order.management.created` from `q.assurance.order.sla`, dead-letter chain `.dlx`/`.dlq`), gives a B2B order a due date from a rule table by customer (`ASSURANCE_ORDER_SLA_RULES`, `customerId=duration`, `*` default 120h: a placeholder chosen by the implementation because the docs give no order level SLA, to be replaced by the owner) and the same monitor marks an order still unfulfilled past it breached once and publishes `evt.order.sla.breached` through the outbox to `ex.domain.assurance` (the clock ends with `evt.order.management.fulfilment.changed` completed, a failed service order is fallout and keeps it running, or with a cancel: `.fulfilment.changed` cancelled or `evt.order.management.cancelled`; a fulfilled or cancelled order never breaches; a breach changes nothing, notifies and escalates nothing; a held order has no clock; B2C and orders without a customer have none) |
| Product Inventory Management (TMF637) | Exists, first slice: `services/product-inventory` (consumes `evt.order.management.completed` (published by Order Management once the saga completed the order, carrying the customer and the items) and stores one `created` product per order item, idempotent on order and item id; read-only TMF637 REST API with a per-customer filter, authenticated with a bearer JWT and customer-scoped (`product:read` own products, `product:read:any` operators and the BFF's and Recommendation's service credentials, `real-product-inventory-api-auth`); compose only, chart and cluster deployment: `gap-025-product-inventory-chart`; no activation or lifecycle states yet) `evt.order.management.termination.requested` (same queue) sets a product `terminated` with its `terminationDate` (first date stands, row kept, the customer checked again; `real-product-termination-order`) |
| Service Catalog Management (TMF633) | Exists, first slice: `services/service-catalog` (ServiceSpecification CRUD over REST, CFS to RFS relationships in PostgreSQL, seeded `CFS_HSI`/`RFS_GPON`; chart disabled by default; publishes `evt.service.specification.created|updated|deleted` through the transactional outbox to `ex.domain.service`, no consumer yet; cluster deployment: `raise-gitops-service-catalog-deployment-items`) |
| Order Decomposition (ANALYSIS s.5) | Exists, first slice: `services/order-decomposition` (no REST API, probes only; consumes `evt.order.management.completed`, maps each product order item by a static rule table keyed by offering id (Fiber 1G bundle: `CFS_HSI` realised by `RFS_GPON`) and publishes the TMF641 service order as `cmd.service.order.create` to `ex.domain.service` through the transactional outbox, once per order; consumed by `services/service-ordering`; compose only (port 8090), chart and cluster deployment: `gap-025-order-decomposition-chart`; rules from the service catalog: `gap-025-order-decomposition-catalog-rules`) `evt.order.management.termination.requested` (same queue) is decomposed into a service order of `delete` items, each naming the service item it takes down (`terminates`), by the offering's rule regardless of the specification's lifecycle status (`real-product-termination-order`) |
| Service Ordering Management (TMF641), Service Order | Exists, first slice: `services/service-ordering` (consumes the decomposition's `cmd.service.order.create` from `q.service.ordering` (dead-letter chain `q.service.ordering.dlx`/`.dlq`) and also over REST; stores the TMF641 service order as `acknowledged`, idempotent per `externalId` (the product order id), and moves it through the state machine `acknowledged` to `inProgress` to `completed` or `failed` (`cancelled` before it ends) by `PATCH`/`cancelServiceOrder`, and a new order with resource facing items starts at once (`inProgress`) and requests one resource order per RFS item from Resource Allocation (`cmd.resource.order.create`, `externalId` = service order id and item id, mandatory through the outbox, `SERVICE_ORDERING_RESOURCE_ALLOCATION`); `evt.resource.order.completed` of every one makes it request the activation of each RFS item from Service Activation (`cmd.service.activation.create`) and `completed` means the service works: the order completes only when every `evt.service.activation.completed` arrived (`gap-025-service-ordering-activation`), the first resource `.failed` or activation `.failed` fails it (with the reason) and releases the resources (`cmd.resource.order.cancel`), as does cancelling or failing it in progress (answers consumed from `q.service.ordering.resource`); every state change is published as `evt.service.order.state.changed` through the transactional outbox to `ex.domain.service`; PostgreSQL; compose only (port 8096), chart and gitops mirror of the topology: `gap-025-service-ordering-chart`; API REST API behind bearer-token auth (`pkg/apiauth`, `gap-025-service-ordering-api-auth`: the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`, every path but the probes needs a token; `serviceorder:read:any` for operators, `serviceorder:create:any`, `serviceorder:update:any` and `serviceorder:cancel:any` for the fulfilment service identity and operators; audit user = token subject; fulfilment itself runs over RabbitMQ, so no HTTP caller needed a token); Order Management consumes the state (`q.order.management.fulfilment`) and records it as the product order's fulfilment, beside the order state, which keeps meaning "checkout saga completed" (`gap-025-service-order-state-to-order-management`; a failed service order is recorded as fallout, handled by `gap-025-assurance-sla-and-fallout`); an order whose activation result never comes fails like one whose resource answer never comes; an order whose resource answer never comes fails with a reason after `SERVICE_ORDERING_FULFILMENT_TIMEOUT` (default 30m) and releases its resource orders, `gap-025-service-order-fulfilment-timeout`; a product order cancel (`evt.order.management.cancelled`, result `cancelled` or `already_cancelled`) cancels the service order of that `orderId` and releases its resources, consumed from `q.service.ordering.cancel` (dead-letter chain `.dlx`/`.dlq`), idempotent and a no-op for a final order; no product order cancel path exists yet but the saga compensation, so the consumer is idle until one is built: `gap-025-service-order-cancel-on-product-order-cancel`) a service order of `delete` items (a terminated product) is resolved against the original service order, deactivates each activated item (`cmd.service.deactivation.create`), and once all are down releases the resources (`cmd.resource.order.cancel`, reason "the product was terminated") and completes; a failed deactivation fails it and keeps the resources; results from `q.service.ordering.activation` (bound to `evt.service.deactivation.completed` and `.failed`) (`real-product-termination-order`); a failed service order is retried when its fallout ticket is resolved with `resolutionCode` `retry` (`evt.troubleticket.resolved` from `q.service.ordering.assurance`, dead-letter chain): a new service order with the failed one's items, `externalId` `<orderId>:retry:<ticketId>` (idempotent per ticket) and `orderId` = the product order, started like any new order; a cancelled product order is not retried and its cancel also cancels a live retry (`gap-025-assurance-resume-failed-service-order`) |
| Service Inventory Management (TMF638) | Exists, first slice: `services/service-inventory` (consumes `evt.service.order.state.changed` from `q.service.inventory` (bound to `ex.domain.service`, dead-letter chain `q.service.inventory.dlx`/`.dlq`); only state `completed` creates services, one TMF638 Service in state `active` per `add` item of the service order carrying its customer (`customerId` of the event) and service specification, idempotent on service order id and item id by a database unique key, every other state ignored; read-only TMF638 REST API `GET service` (`relatedParty.id` and `state` filters, `offset`/`limit` <= 500, `X-Total-Count`) and `GET service/{id}` over PostgreSQL; compose only (port 8100), chart and gitops mirror of the topology: `gap-025-service-inventory-chart`; read API behind bearer tokens (`pkg/apiauth`; `service:read` own services, `service:read:any` operators; service does not start without `AUTH_ISSUER_URL`/`AUTH_AUDIENCE`), chart env: `gap-025-service-inventory-api-auth-chart-env`; a second consumer, `q.service.inventory.cancel` (bound to `ex.domain.order`, `evt.order.management.cancelled`, dead-letter chain `.dlx`/`.dlq`), terminates (state `terminated`, idempotent, audited) the services of a cancelled product order matched on `product_order_id`, a service created after the cancel is born terminated (`cancelled_product_orders`); Resource Inventory is not told, and the service order delete action is `real-product-termination-order`; lifecycle beyond `active`/`terminated`: with `gap-025-service-activation-and-test`) a completed service order of `delete` items terminates the services it names (`terminates`: product order id and service order item id), idempotently, and a service created afterwards is born terminated (`terminated_service_items`) (`real-product-termination-order`) |
| Service Activation (TMF640), Service Test (TMF653) | Exists, first slice, **wired into fulfilment** by `gap-025-service-ordering-activation`: `services/service-activation` (consumes `cmd.service.activation.create`, one per RFS item, from `q.service.activation` (bound to `ex.domain.service`, dead-letter chain `q.service.activation.dlx`/`.dlq`); configures the item on the network through a port whose only adapter is a **mock NMS** (deterministic; refuses the configuration or fails the test of the externalIds or specification ids named in `SERVICE_ACTIVATION_MOCK_FAIL_APPLY` / `_FAIL_TEST`), runs the post-activation service test (a failed test takes the configuration back), and publishes `evt.service.activation.completed` or `.failed` (with the reason and the test result) through the transactional outbox to `ex.domain.service`; idempotent on `externalId`; read-only TMF640 `monitor` and TMF653 `serviceTest` API over PostgreSQL; compose only (port 8102), chart and gitops topology mirror: `gap-025-service-activation-chart`; API behind a bearer token, operators only: scopes `serviceactivation:read:any` and `servicetest:read:any`, `gap-025-service-activation-api-auth`). Service Ordering sends the command for each RFS item after the last resource allocation answer and consumes the results from `q.service.ordering.activation` (bound to `evt.service.activation.completed` and `.failed`, dead-letter chain `.dlx`/`.dlq`): the service order completes only when every test passed and fails with the reason on the first failed one (an Assurance ticket and Order Management fallout follow), the fulfilment timeout and both cancel paths cover an order waiting for results and a late result is ignored; a real NMS adapter and the TMF640 `POST service`: `gap-025-service-activation-followups` `cmd.service.deactivation.create` (same queue) rolls the original activation's configuration back through the NMS port (`Rollback`) and publishes `evt.service.deactivation.completed` or `.failed` (table `deactivations`; the mock refuses the references of `SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK`) (`real-product-termination-order`) |
| Resource Allocation: Resource Ordering (TMF652), Resource Pool (TMF685), Resource Catalog (TMF634) | Exists, first slice: `services/resource-allocation` (consumes `cmd.resource.order.create` and `cmd.resource.order.cancel` from `q.resource.allocation`, dead-letter chain `q.resource.allocation.dlx`/`.dlq`, also over REST: a TMF652 resource order allocates a port, a VLAN id or an ONT per order item from the pools of the network inventory behind `ports.Inventory` (provider contract `docs/interfaces/external/network-inventory.md`; the stand-in is the service's own pool tables, seeded with 8 of each only on request, `RESOURCE_STANDIN_SEED_POOLS`, refused with `APP_ENV=production` unless allowed; its resources can be added and retired), all or nothing, idempotent per `externalId`, with no double allocation under concurrency (row lock with `SKIP LOCKED` plus unique indexes); cancelling a completed order releases its resources; answers `evt.resource.order.completed`, `.failed` and `.cancelled` through the transactional outbox to `ex.domain.resource`; TMF634 resource specifications and pool capacity read APIs over PostgreSQL; pool administration over REST (add a resource, retire one: a retired resource is never allocated, also by the contention wait; `capacity.low` and a `resource pool low` warning at 20% free; the audit trigger records who retired it: the operator's token subject, and the add, retire and administration list need operator scopes that the fulfilment service identity does not hold, `gap-025-resource-allocation-admin-api-auth`); compose only (port 8095), chart and gitops mirror of the topology: `gap-025-resource-allocation-chart`; API behind a bearer token (`gap-025-resource-allocation-api-auth`: `resourceorder:create:any`/`:cancel:any` for the fulfilment identity and operators, `resourceorder:read:any`, `resourcespecification:read:any`, `resourcepool:read:any` for operators, `resourcepool:manage:any` for operators only; audit user is the token subject; the service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`); requested by Service Ordering per RFS item once the product order exists (the checkout saga's INVENTORY step is a capacity check answered by the same service from `q.resource.checkout`, `gap-025-checkout-capacity-hold`: an exhausted pool refuses the checkout before payment); delete action and partial cancellation (`gap-025-resource-allocation-delete-action`: `cancelResourceOrder` / `cmd.resource.order.cancel` with `orderItem [{id, action: delete}]` releases only those items, the order stays `completed` while another item holds a resource and becomes `cancelled` with the last one, concurrent cancel and delete release each resource once, `evt.resource.order.cancelled` lists only the released items and Resource Inventory retires only those; deploy Resource Inventory first; the literal TMF652 form, a new resource order whose item has action `delete` and references the resource to give back, was rejected: the requester knows the order and its item, not a pool resource id, a new order needs its own unique `externalId`, carries items without a specification and must still point at the order it releases from, so an `OrderRequest` with action `delete` stays invalid, `services/resource-allocation/docs/ARCHITECTURE.md` s.4; an item cancelled always has a date, `resource_order_items_cancelled_at_check`, migrations 000007-000008); Resource Inventory TMF639: `services/resource-inventory` (`gap-025-resource-inventory`); the outbox relay copy: `gap-025-resource-allocation-outbox-relay-switch`; an explicit retry of a failed `externalId` was rejected, a new `externalId` retries) |

The five areas explicitly out of scope are listed in `docs/ANALYSIS_BROADBAND.md` s.1.1.

---

## 3. High-Level Architecture (C2)
This diagram shows the primary relationships between the domains for the Order Flow.

```mermaid
graph TD
    subgraph "Channel (Frontend)"
        Store["Web/Mobile Store"]
    end

    subgraph "Market & Sales"
        POCV["POCV (Order Capture)"]
        Cart["Shopping Cart"]
        Offer["Product Catalog"]
        Config["Product Configurator"]
        Qual["Qualification"]
    end

    subgraph "Customer"
        Cust["Customer Mgmt"]
        Bill["Billing/Account"]
        Agree["Agreement"]
    end

    subgraph "Product (Fulfillment)"
        POM["Product Order Mgmt"]
        PInv["Product Inventory"]
    end

    subgraph "Service (Orchestration)"
        SOM["Service Order Mgmt"]
        SInv["Service Inventory"]
        SCat["Service Catalog"]
    end

    subgraph "Resource (Network/Field)"
        ROM["Resource Order Mgmt"]
        WFM["Work Force Mgmt"]
        RInv["Resource Inventory"]
    end

    Store -->|Browse| Offer
    Store -->|Add Item| Cart
    Store -->|Checkout| POCV
    POCV -->|Check| Qual
    POCV -->|Validate| Config
    POCV -->|Submit| POM
    POM -->|Decompose| SOM
    SOM -->|Decompose| ROM
    SOM -->|Schedule| WFM
    POM -->|Bill| Bill
    POM -->|Contract| Agree
```

---

## 4. Detailed Sequence Flows

### 4.1 Phase 1: Browse, Configure & Capture
**Goal**: Customer checks availability at their location, views *eligible* offers, configures one, and submits an order.

> [!IMPORTANT]
> **Performance Note**: To avoid checking thousands of offers, Step 1 performs a **Serviceability Check** (TMF679). It checks "Availability of Technology" (e.g., Is Fiber physically connected?) rather than validating every commercial rule. This returns a list of *eligible categories* (Fiber, 5G), which filters the subsequent Catalog Query. This reduces the search space from 10,000s to <10 valid offers.

```mermaid
sequenceDiagram
    autonumber
    actor User as Customer
    participant FE as Frontend
    participant Qual as TMF679 Qualification
    participant Cat as TMF620 Catalog
    participant Rec as TMF680 Recommender
    participant Cart as TMF663 ShoppingCart
    participant Conf as TMF C027 Configurator
    participant POCV as TMF C002 POCV
    participant Quote as TMF648 Quote
    participant POM as TMF622 ProductOrder

    %% 1. Address Qual (The "Serviceability" Check)
    User->>FE: Enter Address ("123 Main St")
    FE->>+Qual: GET /productOfferingQualification (Address)
    Qual->>-FE: return EligiblePaths ["Fiber", "5G"]

    %% 2. Discovery (Filtered by Eligibility)
    FE->>+Cat: GET /productOffering?category=Fiber
    Cat->>-FE: List "Fiber 1Gbps", "Fiber 300Mbps"
    
    FE->>+Rec: GET /recommendation (Context: Fiber User)
    Rec->>-FE: "Add TV Bundle?"
    
    %% 3. Selection & Config
    User->>FE: Select Bundle
    FE->>+Conf: Validate Configuration(Selection)
    Conf->>-FE: Valid Config

    %% 4. Cart
    User->>FE: Add To Cart
    FE->>Cart: POST /shoppingCart (Items)
    
    %% 5. Checkout
    User->>FE: Proceed to Checkout
    FE->>+POCV: PROCESS Checkout(CartID)
    POCV->>Quote: Create Quote (Calculate Tax/Price)
    POCV->>User: Show total price & Terms
    User->>POCV: Confirm Order
    
    %% 6. Submission
    POCV->>+POM: POST /productOrder
    POM->>POM: Validate & Persist (State: Acknowledged)
    POM-->>-POCV: Order Created (ID: 123)
    POCV-->>-FE: Order Success
```

### 4.2 Phase 2: E2E Fulfillment (Decomposition & Activation)
**Goal**: The Product Order is broken down into Service Orders and Resource Orders to provision the network.

```mermaid
sequenceDiagram
    autonumber
    participant POM as TMF622 ProductOrder
    participant PInv as TMF637 ProductInv
    participant SOM as TMF641 ServiceOrder
    participant SInv as TMF638 ServiceInv
    participant ROM as TMF652 ResourceOrder
    participant WFM as TMF697 WorkOrder
    participant Comm as TMF681 CommMsg

    %% Orchestration Start
    note over POM: State: InProgress
    POM->>PInv: Create "Pending" Product Inventory

    %% Decomposition to Service
    POM->>SOM: POST /serviceOrder (Bundle -> CFS)
    activate SOM
    SOM->>SOM: Decompose CFS -> RFS
    
    %% Decomposition to Resource
    SOM->>ROM: POST /resourceOrder (RFS -> Resource)
    activate ROM
    ROM->>ROM: Allocate IP/Port
    ROM->>ROM: Activate Network Element
    ROM-->>SOM: Resource Active
    deactivate ROM

    %% Field Work (Optional)
    opt Requires Installation
        SOM->>WFM: POST /workOrder (Install Fiber)
        WFM-->>SOM: Work Complete
    end

    %% Service Completion
    SOM->>SInv: Create/Active Service Inventory
    SOM-->>POM: Service Order Completed
    deactivate SOM

    %% Completion
    POM->>PInv: Update Inventory Status: Active
    POM->>Comm: Send "Welcome Email"
    note over POM: State: Completed
```

---

## 5. Decomposition Logic
The central complexity lies in mapping Commercial Offers to Technical Services.

```mermaid
flowchart TD
    subgraph Commercial View
        PO[Product Order]
        Item1[Item: Internet Offering]
        Item2[Item: TV Offering]
        PO --> Item1 & Item2
    end

    subgraph Service View (CFS)
        SO[Service Order]
        CFS1[CFS: High Speed Internet]
        CFS2[CFS: IPTV Service]
    end

    subgraph Resource View (RFS + Res)
        RO[Resource Order]
        RFS1[RFS: GPON Access]
        RFS2[RFS: Multicast VLAN]
        Res1[Resource: ONT Device]
    end

    Item1 -->|Maps To| CFS1
    Item2 -->|Maps To| CFS2
    CFS1 -->|Decomposes To| RFS1
    CFS2 -->|Decomposes To| RFS2
    RFS1 -->|Requires| Res1
```

## 6. Fallout Management
Handling errors (e.g., "Port not available", "Technician failed", "Payment declined").

```mermaid
sequenceDiagram
    autonumber
    participant System as Automatic Process (POM/SOM)
    participant Ticket as TMF621 TroubleTicket
    participant Ops as Operations Center
    participant Comm as TMF681 Communication

    System->>System: Error: Activation Failed
    System->>Ticket: POST /troubleTicket (Severity: High, Context: OrderID)
    System->>System: State: Held / Failed
    
    Ticket->>Ops: Alert Agent
    ops->>Ops: Manual Fix (e.g. Correct Config)
    Ops->>Ticket: PATCH /troubleTicket (Status: Resolved)
    Ticket->>System: Notification: TicketResolved
    
    System->>System: Retry Process
    System->>Comm: Notify Customer ("Delay in activation")
```

---

## 7. Microservice Architecture Guidelines
New services must follow these technical patterns:

### 7.1 Hexagonal Architecture
*   **Domain**: Pure business logic, no framework dependencies.
*   **UseCase**: Application specific business rules, orchestrates Domain.
*   **Adapter (Primary/Driving)**: HTTP Handlers (Gin/Echo), gRPC.
*   **Adapter (Secondary/Driven)**: Postgres Repo (GORM/Pgx), RabbitMQ Publisher.

### 7.2 Communication Patterns
*   **Synchronous (HTTP/gRPC)**: Only for Read operations or "Must-Succeed-Now" validations (e.g. `checkEligibility`).
*   **Asynchronous (Events)**: All state changes across boundaries (e.g., `ProductOrderCreated` event triggers `ServiceOrder`).
*   **Reliability**:
    *   **Transactional Outbox**: Save data and event to DB in one transaction.
    *   **Idempotent Consumer**: Handle duplicate events gracefully.
