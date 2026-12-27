# Credit bureau provider contract

Port: `HistoryStore` at `services/credit-check/internal/core/ports/ports.go:19-24`
(`Find(ctx, customerID) (domain.CreditHistory, error)`). Adapter today:
`services/credit-check/internal/adapter/repository/postgres_repo.go:13-36` (`NewHistoryStore`), a
read of the PostgreSQL table `credit_history`, which "stands in for an outside credit agency"
(`ports.go:19`). Status: the table is a test and staging stand-in; it is not a bureau.

## 1. Purpose and caller

Credit Check scores a checkout. `Assess` in
`services/credit-check/internal/usecase/assess.go:29-56` reads the customer's history from the
store, never from the caller, and feeds the tenure, defaults and arrears into the scoring rules
(`rules-v1`, `services/credit-check/internal/core/domain/credit.go:15`). The decision is approved,
referred or declined (`credit.go:20-26`).

## 2. Operations

### 2.1 Find (`ports.go:23`)

Request: `customerId` (string, opaque platform id, non-blank; a blank id is refused earlier by the
use case, `assess.go:38-39`). A real bureau is keyed by the person or company, not by the platform
id, so the adapter maps `customerId` to the bureau's subject key. That mapping needs the customer's
identifying data from Customer Management and **legal basis and consent** (section 9); it is part of
the adapter, not of the port.

Response (`domain.CreditHistory`, `credit.go:143-151`):

| Field | Type | Unit | Meaning |
|---|---|---|---|
| CustomerSince | time (UTC) | instant | when the customer's file starts; tenure counts from it; zero when unknown |
| DefaultsLast24Months | int | count | missed-payment defaults in the last 24 months, >= 0 |
| ArrearsAmount | float64 | currency units of the customer's market, same as the request's `currency` | overdue balance today, >= 0 |

A customer the bureau has no record of is **not an error**: return the zero `CreditHistory` (clean
history) and a nil error (`ports.go:21-22`, `postgres_repo.go:27-29`). `Assess` scores it with
tenure 0.

Related write port, **not** the bureau: `CustomerSinceStore.RecordCustomerSince`
(`ports.go:28-34`) records the customer's start date from Customer Management events into the same
table. A real bureau adapter may leave tenure to that store; the contract of this document covers
reads only.

## 3. Idempotency

`Find` is a read: safe to repeat and to call concurrently. The platform makes one call per
assessment (no caching today). The provider must return the same answer for repeated calls in a
short interval unless the underlying record changed.

## 4. Errors and mapping

| Provider outcome | Adapter returns | Platform behaviour |
|---|---|---|
| Record found | `CreditHistory`, nil | scored |
| No record for the subject | zero `CreditHistory`, nil | scored as clean |
| Unreachable, timeout, 5xx, throttled, malformed answer | non-nil error | `Assess` returns `read credit history: <err>` (`assess.go:41-43`); the caller **fails closed**, the checkout is not approved on a missing history |
| Subject cannot be matched or no consent | non-nil error | same; never a clean history |

There is no typed error. An adapter must never turn a failure into a clean history: that would
approve customers on missing data. This is the central requirement of the contract.

## 5. Timeouts and retries

The call is on the checkout path, which is a synchronous RPC with a 30 s consumer message timeout
(`services/credit-check/cmd/server/main.go:142`). Adapter deadline: recommended 3 s from
configuration; no retry inside `Find` beyond one quick retry within the deadline. The calling flow
retries or shows the customer that the check could not be done; the contract does not retry a
failed assessment itself.

## 6. Authentication and authorization

Not implemented today (the table is read with the service's database credentials). A real adapter
authenticates with the bureau's scheme (usually mutual TLS plus an API key or OAuth 2.0 client
credentials) from the secret store. The bureau enforces a permissible-purpose declaration; the
adapter sends it on every call.

## 7. Service levels and limits

To be agreed and recorded here. Recommended service levels: availability matching checkout; p95 under 1.5 s; the
bureau's per-second and per-day quotas known to the adapter, with a throttled answer treated as a
transient error. Bureau queries are typically billed per call and some bureaus record each query
against the subject's file, which is a reason to call once per assessment.

## 8. Versioning

The adapter pins the bureau's API major version and maps its fields to the three of section 2.1. A
bureau's own score is **not** used: the platform scores on `rules-v1` from raw facts. A change in
the meaning of a field (for example a different default definition) is a rules change and bumps the
rule set.

## 9. Personal data

Heavily regulated. The bureau receives identifying data of the subject and returns credit data.
The adapter must: query only with a lawful basis and permissible purpose recorded for the
checkout; send the minimum identifying data; not store the bureau's raw answer beyond what the
decision log needs (the log holds customer id, decision, score, reasons and rule set, not the
facts, `assess.go:52-54`); and never log identifying data or the raw answer. Retention and subject
rights follow the platform's data-retention and GDPR tasks.

## 10. Test double and contract test

The stand-in is the `credit_history` table (`repository/dao.go:5-16`: `customer_id`,
`customer_since`, `defaults_last_24_months`, `arrears_amount`) read by `postgresRepo.Find`. The
service only reads it: rows are written by the platform operator, and `customer_since` by
`RecordCustomerSince` (`repository/customer_since.go:21`). In tests the port is also replaced by
in-memory doubles. Use only in tests and staging.

A real adapter must pass a contract test, run against the stand-in and, in staging, against the
bureau's sandbox:

1. A subject with a record returns its `CustomerSince`, defaults and arrears unchanged.
2. A subject with no record returns the zero `CreditHistory` and a nil error.
3. An unreachable or slow provider returns a non-nil error within the deadline, never a zero
   history.
4. A malformed or partial answer (missing arrears) returns a non-nil error.
5. Negative defaults or arrears from the provider are rejected as an error, not passed on.
6. A cancelled context makes `Find` return promptly.
7. The captured log output contains no identifying data or raw answer.

## 11. Not implemented by the current mock

- Any external call: it is a local table, so deadlines, throttling and bureau outages are not
  exercised. (The store already fails closed on a database error, `postgres_repo.go:24-26`.)
- Subject matching, consent and permissible purpose: the key is the platform customer id.
- Currency: `ArrearsAmount` is a plain number "in the currency of their market" (`credit.go:149`);
  a bureau answers in its own currency, so the contract needs an explicit currency on the
  response. Until then the adapter must convert or refuse; the platform has no exchange rates
  (`credit.go:71-73`).
- Validation of the answer (negative counts, non-finite amounts): the table is trusted.
- Authentication, quotas, billing, versioning.
- Refusal to run in production: the table adapter is wired directly in
  `cmd/server/main.go:134`. The real adapter is `real-credit-bureau-port`.
