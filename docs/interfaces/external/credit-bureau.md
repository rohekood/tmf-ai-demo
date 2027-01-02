# Credit bureau provider contract

Port: `Bureau` (`services/credit-check/internal/core/ports/ports.go:30`), the one call
`Lookup(ctx, q) (domain.BureauReport, error)`. Stand-in: `StandIn`
(`services/credit-check/internal/adapter/bureau/standin/standin.go:39`). Status: the stand-in is a
test double, for test and staging only. Production runs a real provider's adapter;
`CREDIT_BUREAU_PROVIDER` selects the adapter and the service refuses the stand-in when
`APP_ENV=production` (section 10). No real provider's adapter exists yet: choosing the agency and
writing its adapter is open work, and this document is what that adapter is built against.

Every citation in this document has the form `` `Symbol` (`path:line`) `` and is checked by a
script against the code (the report of the task that wrote it names it).

## 1. Purpose and caller

A credit bureau (a credit agency) is the external system that reports a subject's payment record:
missed-payment defaults and overdue balances. It is built, run and owned outside this repository.

The only caller is Credit Check. `Assess` (`services/credit-check/internal/usecase/assess.go:58`)
scores a checkout on the facts of rules-v1 (`RuleSet`, `services/credit-check/internal/core/domain/credit.go:15`)
and decides approved, referred or declined. Those facts come from **two separate sources**, and the
caller of Credit Check supplies none of them:

| Source | Port | Owner | Facts |
|---|---|---|---|
| Credit Check's own credit history | `HistoryStore` (`services/credit-check/internal/core/ports/ports.go:22`) | Credit Check | `CustomerSince` (tenure, learned from the customer events), and the defaults and arrears the platform operator recorded |
| The outside credit agency | `Bureau` (`services/credit-check/internal/core/ports/ports.go:30`) | the agency | defaults in the last 24 months, arrears, in the currency of the request |

**Credit Check owns the credit history** (`CreditHistory`,
`services/credit-check/internal/core/domain/credit.go:159`): it is a table of Credit Check's own
database and stays Credit Check's whatever the bureau is. The bureau is not a replacement for it
and is never written by the platform. Tenure always comes from the own history (the bureau supplies
none). Where both know a default count or an arrears amount, **the worse figure counts** (a debt
known to either source is a debt): a bureau that says clean never improves what the platform
knows, and the other way round.

The bureau is asked **only for a request that will be scored**. `Scored`
(`services/credit-check/internal/core/domain/credit.go:247`) refuses an invalid request or a
currency without limits first, and tells an exempt customer (approved without scoring) from a
scored one, so a refused or exempt customer costs no bureau call (a call is billed and some
bureaus record it on the subject's file) and an exempt customer cannot be touched by a bureau
outage. An exempt customer in a currency with no limits is still refused (the market has no credit
policy, whoever asks).

Limits are per currency: the three amount thresholds of the rules are configured per ISO 4217 code
and there is no exchange rate (`NormalizeCurrency`,
`services/credit-check/internal/core/domain/credit.go:267`; the policy is in
`services/credit-check/docs/ARCHITECTURE.md` section 4, "Currency policy"). That is why the bureau
is asked for arrears in the request's currency (section 2.1).

## 2. Operations

### 2.1 Lookup

`Lookup` (`services/credit-check/internal/core/ports/ports.go:36`) is called once per scored
assessment, with the use case's deadline on the context (section 5).

Request, `BureauQuery` (`services/credit-check/internal/core/domain/bureau.go:18`):

| Field | Type | Meaning |
|---|---|---|
| CustomerID | string | the platform's opaque customer id, non-blank (a blank id is refused earlier). A real bureau is keyed by the person or company, so the adapter maps it to the bureau's subject key. That mapping needs the customer's identifying data from Customer Management and **legal basis and consent** (section 9); it is part of the adapter, not of the port |
| Currency | string | ISO 4217 code, upper case, of the request being assessed (blank requests are EUR): the currency the arrears must be reported in |

Response, `BureauReport` (`services/credit-check/internal/core/domain/bureau.go:29`):

| Field | Type | Unit | Meaning |
|---|---|---|---|
| DefaultsLast24Months | int | count | missed-payment defaults in the last 24 months, >= 0 |
| ArrearsAmount | float64 | currency units of `Currency` | overdue balance today, >= 0 and finite |
| Currency | string | ISO 4217 | the currency of `ArrearsAmount`; it **must be the asked one**. The platform has no exchange rates, so the adapter converts or refuses, and says what it reports |

A subject the bureau has no record of is **not an error**: return the report with no defaults, no
arrears and the asked currency, and a nil error. `Assess` scores it as clean (tenure comes from the
own history).

The use case does not trust the adapter's answer: `Validate`
(`services/credit-check/internal/core/domain/bureau.go:40`) rejects a negative count, a negative or
non-finite amount and a currency other than the asked one, and the use case treats such a report
exactly like a failed call (section 4). The error text never carries the reported values.

### 2.2 The history store is not a bureau

`HistoryStore.Find` (`services/credit-check/internal/core/ports/ports.go:25`) reads Credit Check's
own database table `credit_history` (`CreditHistoryTable`,
`services/credit-check/internal/adapter/repository/dao.go:6`) through `NewHistoryStore`
(`services/credit-check/internal/adapter/repository/postgres_repo.go:17`). It is **not** an
external call and has no provider contract: its failure is an internal error and the caller fails
closed (section 4). Its customer start date is written from Customer Management's events by
`RecordCustomerSince` (`services/credit-check/internal/adapter/repository/customer_since.go:32`),
and the defaults and arrears the platform recorded itself by the operator's seed script
(`scripts/seed/seed-credit-history.sh`). A bureau adapter never touches it.

### 2.3 Erasure: none by default (`Forget`, optional)

Depends on: owner decision 2026-12-28 (question 3 of `real-gdpr-erasure-contract`: a delete request to
every provider by default; "the equivalent or a documented none"), `docs/architecture/PERSONAL_DATA.md`
sections 3.14, 4.7 (credit data: deleted unless open arrears or a recent default, decided 2026-12-28)
and 4.11, and the common rules in [README.md](README.md) "Erasure at the provider". The port has `Lookup`
only.

**Default: none.** A credit bureau is an independent controller of its own file, not a processor that
holds a copy for the platform. The enquiry the platform made is recorded in the bureau's file as a lawful
enquiry and kept for the bureau's own statutory or regulatory period; the platform has no operation to
delete it and a delete request from the platform would not bind the bureau. The data subject's right
against the bureau is exercised at the bureau. So:

* the adapter has **no erasure method**; credit-check reports `provider.credit-bureau` as **`retained`**
  at once, and the outcome states the bureau's retention for enquiries: **X = the agency's statutory
  retention for enquiries, to be written into the agreement and the runbook when the agency is chosen
  (not decided; it differs by country and agency)**;
* the platform **sends nothing new to the bureau at erasure**, so no identifying data leaves the
  platform for the purpose of erasing;
* what the platform can and does erase is its own side: `credit_history` and `credit_exemptions` by the
  rule of 4.7, and the bureau's **answer** is not stored beyond the decision log (section 9), which is
  covered by the credit-check erasure (`PERSONAL_DATA.md` section 3, `real-gdpr-erasure-credit-check`).

**Optional `Forget`.** If the chosen agency offers a subject deletion or suppression for the enquiries a
client made (some agencies let a client withdraw or flag its own enquiry records) the adapter implements

```go
Forget(ctx context.Context, req ForgetRequest) (ForgetResult, error)
```

and the common rules apply (README): request by the **bureau's own subject reference** (the agency's
file id returned by `Lookup`, stored in the provider erasure task for the retry only; the stand-in and
the current `BureauReport` carry none), idempotency key `erasure-<customerRef>-credit-bureau`, outcomes
`deleted`, `nothing_found` and `retained`, retry with no ceiling, completion as
`service: provider.credit-bureau`. The adapter's contract test adds the erasure cases only when it
implements `Forget`.

**Stand-in.** It reads the platform's own table, so there is nothing at a provider: `retained` is
never reported for it; it reports `nothing_found`, and the table's own erasure is `real-gdpr-erasure-credit-check`.

## 3. Idempotency

`Lookup` is a read: safe to repeat and to call concurrently. The platform makes one call per
assessment (no caching, no retry by the use case). The provider must return the same answer for
repeated calls in a short interval unless the underlying record changed. Bureau queries are
typically billed per call and some bureaus record each query against the subject's file, which is a
reason to call once per assessment.

## 4. Errors and mapping

There is no typed error from the adapter: any non-nil error means the bureau gave no usable answer.
`lookupBureau` (`services/credit-check/internal/usecase/assess.go:123`) applies the deadline and
validates the report; `Assess` maps the outcome.

| Provider outcome | Adapter returns | Platform behaviour |
|---|---|---|
| Record found | `BureauReport`, nil | scored together with the own history (the worse figure counts) |
| No record for the subject | zero-count `BureauReport` in the asked currency, nil | scored as clean |
| Unreachable, timeout, 5xx, throttled | non-nil error | **referral** (below) |
| Malformed or partial answer, a negative or non-finite value, another currency | non-nil error (or a report `Validate` rejects) | **referral** |
| Subject cannot be matched, or no consent | non-nil error | **referral**; never a clean report |
| The caller gave up (the request's context is done) | the context's error | no decision: `Assess` returns the error (`read credit bureau: ...`), the caller sees the `internal` envelope or its own timeout |

**The defined outcome of a bureau outage or timeout is a referral** (owner decision recorded on the
task `real-credit-bureau-port`). `WithoutBureau`
(`services/credit-check/internal/core/domain/credit.go:301`) takes the assessment made on the facts
the platform holds itself and:

* leaves a **decline** as it is (the own facts already refuse the order; the bureau could only add
  to them);
* turns anything else into **referred** with the reason `BUREAU_UNAVAILABLE`
  (`ReasonBureauUnavailable`, `services/credit-check/internal/core/domain/credit.go:44`) added to
  the reasons the own facts earned.

It is never an approval: an order is not approved on a record that is incomplete. The decision is
logged (`credit check assessed`) after a warning (`credit bureau gave no usable answer; the
decision rests on the platform's own history`) that carries the adapter's error, so an operator
can alert on it.

Why a referral, and what was rejected: a **refusal** (decline, or the old internal error that made
the checkout 502) would lose or bounce every order for the length of an outage that is the
platform's or the agency's fault, not the customer's; an **approval** would take credit risk on
missing data, which is what this contract exists to prevent. A referral uses the mechanism the
platform already has for "a person must decide": the order is stored in TMF622 state `held`
(`docs/design/04_order_capture_saga.md` section 7). The owner's rule for a held order applies to it:
the operator is reminded after about 4 working hours and the order is rejected automatically after
about 3 days with the reason "review expired". **That reminder and expiry are not built yet**: they
are the open task `gap-025-credit-referral-review-sla`. Until it lands, a held order waits for an
operator, and the operator notification is the log record
`Credit referral: order held, operator review needed`
(`OperatorReviewLogMessage`, `services/pocv/internal/core/domain/credit.go:115`), whose reasons list
`BUREAU_UNAVAILABLE`.

What every caller of Credit Check does with the outcome (all three already handle `referred` and
carry the reasons through, so no caller needed a change except the customer-facing copy):

| Caller | On `referred` with `BUREAU_UNAVAILABLE` |
|---|---|
| BFF checkout pre-check (`creditPrecheck`, `services/self-service/bff/internal/transport/http/credit_precheck.go:88`) | 202, `cmd.order.checkout.submit` carries `creditReferral {reasons}` and the saga starts with the order held. It waits at most `creditRPCTimeout` (`services/self-service/bff/internal/transport/http/credit_precheck.go:33`, 10 s) for the answer, so the bureau deadline must stay well under it |
| POCV quote handover (`creditGate`, `services/pocv/internal/usecase/saga_lifecycle.go:194`) | the saga starts held, as for any referral |
| Order Management, the held order's note (`"Held for credit review"`, `services/order-management/internal/adapter/handler/rest_handler.go:309`) | the note reads "Held for credit review: BUREAU_UNAVAILABLE" |
| Self-service UI (`REASON_COPY`, `services/self-service/ui/src/features/ordering/creditRefusal.ts:16`) | the order status page says "we could not reach the credit agency to complete the check" |

## 5. Timeouts and retries

The call is on the checkout path, a synchronous RPC: the BFF waits 10 s and the consumer's message
timeout is 30 s (`WithMessageTimeout`, `services/credit-check/cmd/server/main.go:195`). The
use case gives the call a deadline: `CREDIT_BUREAU_TIMEOUT`, default 3 s
(`DefaultBureauTimeout`, `services/credit-check/internal/usecase/assess.go:17`), a positive Go
duration of at most 8 s: the BFF waits 10 s, so a longer deadline would let the checkout give up
before the referral could be returned, and the service refuses to start with such a value
(`maxBureauTimeout`, `services/credit-check/cmd/server/bureau.go`). The adapter should honour it through the context and return an error by then, but the
deadline does not depend on it: the use case runs the call in its own goroutine and stops waiting
when the call context is done (`lookupBureau`, `services/credit-check/internal/usecase/assess.go`), so
an adapter that ignores the context cannot hold `Assess` past the deadline. The answer goes over a
channel with room for one value: an answer that arrives late finds no reader, is dropped, and the
goroutine ends with the adapter's call (a call that never returns holds that one goroutine and
nothing else; the adapter's own client timeouts bound it). No
retry inside `Lookup` beyond one quick retry within the deadline; the use case does not retry.
A call that runs out of time is an outage (a referral, section 4), not a failure of the request.

## 6. Authentication and authorization

Not implemented by the stand-in. A real adapter authenticates with the bureau's scheme (usually
mutual TLS plus an API key or OAuth 2.0 client credentials) from the secret store
(`docs/PRODUCTION_SECRETS.md`). The bureau enforces a permissible-purpose declaration; the adapter
sends it on every call.

## 7. Service levels and limits

To be agreed and recorded here. Recommended: availability matching checkout; p95 under 1.5 s; the
bureau's per-second and per-day quotas known to the adapter, with a throttled answer treated as an
error (a referral). Every outage costs referrals a person must review, so the agreed availability
is also an operating cost.

## 8. Versioning

The adapter pins the bureau's API major version and maps its fields to the report of section 2.1.
A bureau's own score is **not** used: the platform scores on `rules-v1` from raw facts. A change in
the meaning of a field (for example a different default definition) is a rules change and bumps the
rule set.

## 9. Personal data

Heavily regulated. The bureau receives identifying data of the subject and returns credit data.
The adapter must: query only with a lawful basis and permissible purpose recorded for the
checkout; send the minimum identifying data; not store the bureau's raw answer beyond what the
decision log needs (the log holds customer id, cart and order ids, decision, score, reasons and
rule set, not the facts); and never log identifying data or the raw answer. Retention and subject
rights follow the platform's data-retention and GDPR tasks. **Erasure:** the bureau keeps its enquiry
record for its own statutory period and the platform cannot delete it (section 2.3: `retained`, the
period X is named in the agreement).

## 10. Test double and contract test

### The stand-in and how it is chosen

The stand-in (`StandIn`, `services/credit-check/internal/adapter/bureau/standin/standin.go:39`)
answers from Credit Check's own history store, which is what the service did before the bureau was
a port: the defaults and arrears of the `credit_history` row, in the asked currency. A customer
with no row is a clean report. It makes no external call, so it exercises no deadline, throttling
or outage by itself; for a smoke run it has two test settings. Use only in tests and staging.

`readBureauConfig` (`services/credit-check/cmd/server/bureau.go:55`) reads the environment before
the database or the broker is opened, so a bad choice stops the start:

| Variable | Meaning |
|---|---|
| `CREDIT_BUREAU_PROVIDER` | the adapter; unset is `standin`, the only one today; any other value is refused as unknown |
| `CREDIT_BUREAU_ALLOW_STANDIN` | `true` or `false`; with `APP_ENV=production` (or `prod`) the stand-in is **refused unless this is `true`**, and then a warning is logged at every start |
| `CREDIT_BUREAU_TIMEOUT` | the deadline of each call, default `3s`; at most `8s` (longer is refused at start, see section 5) |
| `CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS` | comma-separated customer ids the stand-in fails for, as an unreachable bureau would (test setting) |
| `CREDIT_BUREAU_STANDIN_SLOW_IDS`, `CREDIT_BUREAU_STANDIN_DELAY` | ids whose answer takes the delay (default 1 m, ended by the context), to exercise the deadline (test settings) |

The three test settings are **refused with `APP_ENV=production` even when the stand-in is
allowed**: they would send real customers' orders to review. `docker-compose.yml` and the
`credit-check` chart (`env.appEnv`, `env.bureauProvider`, `env.bureauAllowStandin`,
`env.bureauTimeout`) forward the variables; the chart has no value for the test settings.

### The contract test

`bureaucontract` (`services/credit-check/internal/core/ports/bureaucontract/contract.go`) holds the
reusable test: `Check` (`services/credit-check/internal/core/ports/bureaucontract/contract.go:65`)
runs the behaviour below against a `Bureau` and returns every violation, given a `Fixture`
(`services/credit-check/internal/core/ports/bureaucontract/contract.go:22`) of subjects the
provider is known to answer for in a certain way. The stand-in passes it in
`standin_test.go`; a real adapter must pass it too, against the stand-in's rules in its own unit
tests and against the bureau's sandbox in staging. The broken-adapter tests in `contract_test.go`
prove that each rule is caught.

1. A subject with a record returns it unchanged, and a repeated call gives the same answer.
2. A subject with no record returns no defaults, no arrears, the asked currency and a nil error.
3. An unreachable provider returns a non-nil error, never a report.
4. A provider slower than the context deadline returns a non-nil error within the deadline.
5. A malformed or partial answer (missing arrears, a negative count) returns a non-nil error.
6. A cancelled context makes `Lookup` fail with the context's error promptly.
7. The log output (the default logger) contains none of the subject's identifying data.

The use case's own tests (`internal/usecase/assess_test.go`) pin the mapping of section 4: a failed
call, a bad report and a timeout are referrals, a decline of the own facts stands, an exempt or
refused request is not looked up, and the caller giving up is an error.

## 11. Not implemented by the stand-in

* The erasure outcome (section 2.3): the `provider.credit-bureau` confirmation (`retained` by default,
  `Forget` only if the agency offers one) and the provider erasure task for it.
* Any external call: a local table, so throttling and real outages are not exercised (the test
  settings above only imitate an outage and a delay).
* Subject matching, consent and permissible purpose: the key is the platform customer id.
* Currency: the table has no currency, so the stand-in reports the asked currency without
  converting anything (the customer belongs to one market). A real bureau reports in its own
  currency and its adapter converts or refuses.
* Validation of a provider's answer beyond the use case's `Validate`: the table is trusted (and its
  `CHECK` constraints refuse negative values).
* Authentication, quotas, billing, versioning.
* The real adapter itself, and the reminder and expiry of a held order (`gap-025-credit-referral-review-sla`).
