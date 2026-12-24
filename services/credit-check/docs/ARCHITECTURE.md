# Architecture: Credit Check Service

## Overview
Credit Check scores a customer with **deterministic rules** (no external bureau) and answers a
command with `approved`, `declined` or `referred`. It is the Sales "Credit Check" component of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.6, `docs/ANALYSIS_BROADBAND.md` s.1.1 and s.5.1; owner
answer D to Q1 on `gap-025-order-to-cash-scope`). The BFF checkout calls it before it submits an order (section 5).

It is **stateless**: no database, no outbox, no replicas. Every answer is a pure function of the
request, so a redelivered command is simply answered again and replicas need no coordination.

## 1. Flow

```
caller --cmd.credit.check.assess (reply-to, correlation-id)--> ex.domain.sales -> q.credit.rpc
credit-check --answer on the caller's reply-to queue--> caller
```

The exchange, the queue, its dead-letter exchange/queue and the binding are provisioned by
`scripts/rabbitmq/definitions.json` (pinned by `cmd/server/topology_test.go`). A command without a
reply-to or correlation id is dead-lettered (it can never be answered).

## 2. Request (`cmd.credit.check.assess`)
```json
{"customerId": "c-1", "monthlyAmount": 49.90, "currency": "EUR",
 "tenureMonths": 30, "defaultsLast24Months": 0, "arrearsAmount": 0,
 "cartId": "cart-1", "orderId": "9f1c..."}
```
The service has no customer data of its own: **the caller supplies the facts the rules score**
(section 5 says where the BFF reads them). `customerId` is required; the
numbers must not be negative. `currency` is informational: the thresholds below assume one
currency (EUR), so a multi-currency caller must convert first (the BFF checkout refuses a cart in
another currency rather than convert). `cartId` and `orderId` are optional and never scored: they
correlate the decision log line with the checkout (`docs/ANALYSIS_BROADBAND.md` s.6.1); the BFF
sends the saga id as `orderId`, the only identifier the order has before the saga runs.

## 3. Answer
```json
{"customerId": "c-1", "decision": "approved", "score": 610,
 "reasons": ["TENURE_24M"], "ruleSet": "rules-v1"}
```
An invalid request gets the standard envelope instead of a decision, so the caller never waits for
its RPC timeout: `{"error": "...", "code": "invalid_request"}` (`internal` for anything else; the
raw error is logged, never sent). `reasons` lists the rules that applied, as stable codes. `ruleSet`
names the rules version so a logged decision can be traced to the rules in force; bump it when a
weight or threshold changes.

## 4. Rules (`internal/core/domain/credit.go`, rules-v1)
Score = 550 (base) + adjustments:

| Rule | Adjustment | Reason code |
|------|------------|-------------|
| Tenure of 12 to 23 months | +30 | `TENURE_12M` |
| Tenure of 24 months or more | +60 | `TENURE_24M` |
| Defaults in the last 24 months | -120 each, at most 3 counted | `PRIOR_DEFAULTS` |
| Arrears above 0 and under 100 | -60 | `ARREARS` |
| Arrears of 100 or more | -150 | `ARREARS` |
| Monthly amount above 250 | -60 | `HIGH_MONTHLY_COMMITMENT` |

* Every weight is a multiple of 30 and the base is 550, so scores move in steps of 30: a score of
  549 or 399 is unreachable. The thresholds are only ever met exactly (550 approved, 400 referred)
  or missed by a whole step (490 referred, 370 declined); the tests pin both boundaries.
* **Approved** at a score of 550 or more, **referred** from 400 to 549, **declined** below 400.
* **Hard decline**: arrears of 500 or more are declined whatever the score
  (`ARREARS_LIMIT_EXCEEDED`).
* **Exempt customers** (`CREDIT_EXEMPT_CUSTOMER_IDS`, the broadband analysis's `SKIP_CREDIT_CHECK`
  list, for example VIP customers) are approved without scoring: score 0, reason `EXEMPT_CUSTOMER`.
* A new customer with a clean record scores 550 and is approved; one default of a long-standing
  customer is referred; two defaults are declined.

## 5. How the result reaches checkout (delivered by `gap-025-credit-check-checkout-precheck`)
**A pre-check, not a saga step.** The BFF's checkout endpoint (`POST /api/orders/checkout`,
`services/demo-ui/bff/internal/transport/http/credit_precheck.go`) reads the facts, asks Credit
Check, and only publishes `cmd.order.checkout.submit` when the answer is `approved`:

| Answer | Checkout response |
|--------|-------------------|
| `approved` | proceeds: 202 and the saga command is published |
| `declined` | 422, `{"error": "Credit check declined (REASONS).", "decision", "reasons", "correlationId"}` |
| `referred` | 422, `{"error": "Your order is under review and cannot be placed yet (REASONS).", ...}` (no referral workflow exists yet) |
| no answer in 10 s | 504, nothing published (**fail closed**) |
| error envelope, unreadable or unknown answer | 502, nothing published |
| cart not in EUR | 422 before Credit Check is asked (no conversion; the thresholds are in EUR) |

Before the pre-check (and whether or not it is on) the checkout refuses a request without
`customerId` (400) and a cart whose customer is missing or not the requester (422, code
`CART_HAS_NO_CUSTOMER` / `CART_OF_OTHER_CUSTOMER`), so no order is ownerless
(`services/demo-ui/docs/ANALYSIS_ORDERING.md` s.3.9).

Fail closed because a missing answer must not let an unscored order reach the saga, and the
customer can simply retry. The cost is that checkout needs Credit Check to be deployed and up.

**Rollout switch: `CREDIT_PRECHECK_ENABLED` (BFF).** The pre-check is off by default in code and in
the `bff` chart (`env.creditPrecheckEnabled: false`) because every main release auto-deploys the
BFF image (Flux semver policy) while credit-check is not yet deployed in the cluster; fail closed
would otherwise turn every live checkout into a 504. Off, the checkout is exactly as before: no
cart, customer or credit RPC and `customerId` stays optional. On (`true` in `docker-compose.yml`,
where credit-check runs) it behaves as described above. Enable it in the cluster only after the
credit-check chart and its RabbitMQ topology are live (`raise-gitops-credit-check-deployment-items`).
An unparsable value stops the BFF at startup.

The facts: the monthly amount and currency are the cart's total (`query.cart.get`, an unpriced
cart is 0 EUR); the tenure is the whole months since the customer's `validForStart` (its
`createdAt` when unset); defaults and arrears are the customer characteristics
`creditDefaultsLast24Months` and `creditArrearsAmount` of customer-management (`query.customer.get`).
customer-management's credit profile only holds a risk score, so these two optional
characteristics are the minimal source: **absent means no record (zero)**, an unreadable value
refuses the checkout. Persisting real credit history is a later slice.

**Demo flow.** A fresh demo customer (tenure 0, no characteristics) scores 550 and is approved, but
a cart total above 250 EUR adds the high-commitment penalty (550 - 60 = 490) and is `referred` (422
"under review"). The seeded catalog (`scripts/seed/seed-catalog.sh`) has one offering, Fiber Internet
1000 at 49.90 EUR per month, so a typical demo cart (one to five units, up to 249.50 EUR) is approved;
only six or more units trip the referral. This is therefore documented rather than changed: seeding a
`validForStart` for demo customers would hide the rules from the demo.

Why not a saga step: the owner decision on Q1 keeps the saga at three steps (reserve resource,
authorize payment, create order); a credit step would add a state, a timeout and a compensation
for an outcome that is a business rule known before any resource is reserved, and `referred` has
no saga meaning (a human review is asynchronous). The pre-check leaves the saga contract
(`docs/design/04_order_capture_saga.md`) and `docs/interfaces/` untouched.

## 6. Operations
* Config: `RABBITMQ_URL`, `HTTP_PORT` (probe server, default 8080), `CREDIT_EXEMPT_CUSTOMER_IDS`
  (comma-separated). No database.
* Probes: `/healthz` (liveness), `/readyz` and `/health` (broker connection).
* Logging: structured JSON (`log/slog`). Each decision is logged (`credit check assessed`: customer, cart and order ids,
  decision, score, reasons, rule set); with no database, the log is the audit trail.
* Chart: `releases/charts/credit-check`, disabled by default in the `tmf-platform` umbrella; the BFF
  switch that makes checkout depend on it is `bff.env.creditPrecheckEnabled` (default false). Cluster
  deployment items (the `ex.domain.sales` exchange and `q.credit.rpc` bindings) belong to tmf-gitops
  (`raise-gitops-credit-check-deployment-items`).
* Known limits of this first slice: rules are fixed in code (a rule-set change is a release),
  persisted decision history, referral workflow and Prometheus metrics are not built.
