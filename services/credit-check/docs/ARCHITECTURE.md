# Architecture: Credit Check Service

## Overview
Credit Check scores a customer with **deterministic rules** (no external bureau) and answers a
command with `approved`, `declined` or `referred`. It is the Sales "Credit Check" component of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.6, `docs/ANALYSIS_BROADBAND.md` s.1.1 and s.5.1; owner
answer D to Q1 on `gap-025-order-to-cash-scope`). This is the **first slice**: the service exists
and answers; nothing calls it yet (see section 5).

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
 "tenureMonths": 30, "defaultsLast24Months": 0, "arrearsAmount": 0}
```
The service has no customer data of its own: **the caller supplies the facts the rules score**
(customer-management's credit profile is the natural source). `customerId` is required; the
numbers must not be negative. `currency` is informational: the thresholds below assume one
currency (EUR), so a multi-currency caller must convert first (`gap-025-credit-check-checkout-precheck`).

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

## 5. How the result reaches checkout (decision, not implemented)
**Recommended: a pre-check, not a saga step.** The checkout caller (the BFF's checkout endpoint,
which already speaks RPC to customer-management and the cart) assembles the facts, asks Credit
Check, and only publishes `cmd.order.checkout.submit` when the answer is `approved`:
`declined` is rejected with the reasons, `referred` is rejected as "under review" (no manual
review flow exists yet). Why not a saga step: the owner decision on Q1 keeps the saga at three
steps (reserve resource, authorize payment, create order); a credit step would add a state, a
timeout and a compensation for an outcome that is a business rule known before any resource is
reserved, and `referred` has no saga meaning (a human review is asynchronous). The pre-check
leaves the saga contract (`docs/design/04_order_capture_saga.md`) and `docs/interfaces/`
untouched. The change itself is `gap-025-credit-check-checkout-precheck`.

## 6. Operations
* Config: `RABBITMQ_URL`, `HTTP_PORT` (probe server, default 8080), `CREDIT_EXEMPT_CUSTOMER_IDS`
  (comma-separated). No database.
* Probes: `/healthz` (liveness), `/readyz` and `/health` (broker connection).
* Logging: structured JSON (`log/slog`). Each decision is logged (`credit check assessed`: customer,
  decision, score, reasons, rule set); with no database, the log is the audit trail.
* Chart: `releases/charts/credit-check`, disabled by default in the `tmf-platform` umbrella. Cluster
  deployment items (the `ex.domain.sales` exchange and `q.credit.rpc` bindings) belong to tmf-gitops
  (`raise-gitops-credit-check-deployment-items`).
* Known limits of this first slice: rules are fixed in code (a rule-set change is a release),
  persisted decision history, referral workflow and Prometheus metrics are not built.
