# Recommendation ranking model provider contract

Port: `Ranker` (`services/recommendation/internal/core/ports/ports.go`), the one call
`Rank(ctx, req domain.RankRequest) ([]string, error)`. Adapters:
`services/recommendation/internal/adapter/ranker/ranker.go` (`RuleOrder`, the default; `Mock`, a
test double; `HTTP`, the adapter for this contract). Status: no provider is chosen and none is
called; `RECOMMENDATION_RANKER` defaults to `rule`. The mock is for test and staging only.

## 1. Purpose and caller

A ranking model re-orders the offers the recommendation rules already produced. The only caller is
the Recommendation service (`Service.Recommend`). The rules remain the candidate generator and the
guard rails: a held, unavailable, unpriced or other-currency offering is never a candidate, so the
provider can neither add an offering nor re-enable a blocked one. The provider's answer is only a
preference order.

## 2. Operations

`POST <RECOMMENDATION_RANKER_URL>`, `Content-Type: application/json`. Called once per
recommendation with at least two candidates. Not state-changing at the provider; safe to repeat.

Request:

| Field | Type | Required | Notes |
|---|---|---|---|
| `tier` | string | yes (may be empty) | the customer's tier, for example `Standard`, `Premium`, `VIP` |
| `heldCategories` | string[] | yes (may be empty) | distinct category names of what the customer holds, sorted |
| `candidates[].id` | string | yes | catalog offering id; the only identifier the answer may use |
| `candidates[].categories` | string[] | yes | category names |
| `candidates[].type` | string | yes | `acquisition`, `up-sell` or `cross-sell` |
| `candidates[].rule` | string | yes | the rule that produced it (for example `UPSELL_NEXT_TIER`) |
| `candidates[].price` | number | yes | monthly recurring price |
| `candidates[].currency` | string | yes | ISO 4217 |

Response `200`: `{"ranking": ["<id>", ...]}`, best first. Ids must come from `candidates`, each at
most once. Ids left out are appended after the ranked ones in rule order.

## 3. Idempotency

None needed: the call has no side effect and no key is sent.

## 4. Errors and mapping

Any non-200 status, an unparsable body, a body without `ranking`, a transport error or a
timeout is a port error. An answer naming an unknown or repeated id is `domain.ErrBadRanking`. All
of them are handled the same way: the Recommendation service logs a warning and serves the rule
order. Nothing is retried within a request.

## 5. Timeouts and retries

`RECOMMENDATION_RANKER_TIMEOUT` (default 2s) bounds a call, as the HTTP client timeout and the
request context. No retries: the next request asks again.

## 6. Authentication and authorization

Optional `Authorization: Bearer <key>` with `RECOMMENDATION_RANKER_API_KEY`. The key comes from a
Kubernetes Secret delivered through gitops (SOPS), never from the repository or an image. The URL
must be https with `APP_ENV=production`.

## 7. Service levels and limits

The platform tolerates any outage (rule order), so no availability is required. The answer is read
up to 1 MiB. The provider should answer well within the timeout: a recommendation is on a page load.

## 8. Versioning

Additive: the provider ignores request fields it does not know; the platform ignores answer fields
other than `ranking`. A breaking change is a new URL.

## 9. Personal data

None crosses the boundary by design: no customer id, name, email, phone, address or any other
contact data. The customer's tier and the categories of held products are not identifying alone;
the request carries nothing that links it to a customer. The provider must not be given a way to
join requests to a person and should not keep request bodies beyond what abuse handling needs.
Choosing a provider that trains on submitted data needs the owner's approval.

## 10. Test double and contract test

`Mock` orders dearest first per currency, then by id: deterministic and different from the rule
order so a test can tell it was used. `ranker_test.go` runs the `HTTP` adapter against an httptest
provider; a real provider's sandbox must pass the same request and response shape.

## 11. Not implemented by the current mock

A real model's notion of relevance: the mock uses price only. No provider, account or budget
exists yet (open question on `gap-025-recommendation-ai-ranker-provider`).
