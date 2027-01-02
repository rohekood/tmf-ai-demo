# NMS provider contract

Port: `Network` at `services/service-activation/internal/core/ports/ports.go:77` and
`ServiceTester` at `ports.go:96`. Mock: `services/service-activation/internal/adapter/nms/mock.go:18`
(`Mock`, implementing both, asserted at `mock.go:25-28`).
Status: the mock is for test and staging only. The HTTP adapter `nms.HTTP`
(`services/service-activation/internal/adapter/nms/http.go`) implements the contract against a REST NMS (wire protocol in
section 12); it is selected by `SERVICE_ACTIVATION_NMS_URL`. A vendor with another protocol writes its own adapter and has to
pass the contract test (section 10).

## 1. Purpose and caller

Service Activation consumes the activation command for one RFS item of a service order. It asks the
network management system to configure the service (`Apply`), asks for a post-activation service
test (`Test`), and takes the configuration back when the test fails (`Rollback`). The calls are made
by `execute` in `services/service-activation/internal/usecase/activation.go:111-131`. One adapter
type usually implements both ports, but they may be separate providers.

## 2. Operations

### 2.1 Apply (`ports.go:81`)

Configures the service and returns the network's reference to the configuration.

Request (`domain.ActivationRequest`, `services/service-activation/internal/core/domain/domain.go:66-76`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| externalId | string | yes | idempotency key, `<service order id>:<item id>`, 1-128 characters (`domain.go:38`) |
| serviceOrderId | string | yes | 1-128 characters |
| itemId | string | yes | 1-128 characters |
| sagaId | string | no | correlation id, may be empty |
| serviceSpecification.id | string | yes | 1-128 characters; names the RFS, for example `RFS_GPON` |
| serviceSpecification.type | string | no | specification type |
| characteristics | list of {name, value} | no | at most 50; name 1-128 characters, value at most 1024 characters, both strings (`domain.go:39-41`); units are those of the characteristic, carried in the value |

The request has been validated by `ActivationRequest.Validate` (`domain.go:79`) before the adapter
sees it, so the provider can rely on the limits above.

Response: `ref` (string, opaque, non-empty), the network's reference to the configuration. It is
stored as `configurationRef` on the activation and passed back to `Test` and `Rollback`. The
platform does not parse it. Recommended maximum: 256 characters.

### 2.2 Test (`ports.go:99`)

Runs the post-activation service test of the service configured as `ref`.

Request: the same `ActivationRequest` and `ref`.
Response (`ports.TestResult`, `ports.go:90`): `passed` (bool), `detail` (string; the platform keeps at
most 512 characters, `domain.go:45`).

A test that ran and failed is a normal response with `passed=false` and a `detail`. An error means
the test could not run.

### 2.3 Rollback (`ports.go:86`)

Takes the configuration `ref` back after a failed test. No response data. It is called after
`Test` returned `passed=false`, and to take a terminated product's configuration down (below). A rollback that fails is logged and recorded
(`RolledBack=false` (`domain.go:123`) on the activation, `activation.go:153-160`); the configuration then stays on the
network and an operator must remove it, so a provider should make rollback reliable.

`Rollback` is also how a **terminated product is taken down** (`real-product-termination-order`): for each resource facing service of the
product Service Ordering sends `cmd.service.deactivation.create`, and Service Activation calls `Rollback(ref)` with the `configurationRef`
the original activation stored, no matter how long ago it was applied (`takeDown` (`services/service-activation/internal/usecase/activation.go:306`),
the call at `activation.go:317`). Here the call's outcome decides the service order, so the contract is stricter than after a failed test:
* success (`nil`): the configuration is gone; the deactivation completes and the service order goes on to release the resources;
* a definite refusal, `fmt.Errorf("%w: <reason>", domain.ErrRejected)` (`activation.go:318-321`): the deactivation is recorded as failed with the
  reason, the delete service order fails and **keeps its resources** (a configuration that may still run must not free its port);
* any other error (unreachable, timeout, 5xx): the command is retried by the consumer and, past the consumer's ceiling, dead-lettered; the
  deactivation stays `requested` and the service's resumer keeps retrying it until the retry budget (section 5) is used up, when it is
  recorded as failed (`network unavailable, gave up retrying`, `services/service-activation/internal/usecase/activation.go:306-330`),
  the delete service order fails and keeps its resources.
A provider must therefore return `nil` for a `ref` it does not know or has already taken back (the idempotency rule of section 3 is what makes
the redelivery of a deactivation safe), and `ErrRejected` only for a refusal that retrying cannot change.

**Decision (`real-product-termination-order-followups`): the port keeps one operation, `Rollback`, and does not get a `Deactivate`.** Both uses
ask the provider the same thing, "remove the configuration `ref` names and answer `nil` when it is already gone"; what differs is only
when it is asked and what the platform does with the answer, and that is the platform's business (the deactivation is a separate
aggregate with its own result events). A second operation would double the provider's API and the contract tests for one behaviour, and
a provider that implemented `Rollback` for an unfinished activation only would still need the stricter reading below, so the name would
not remove the requirement. Rejected: renaming `Rollback` to `Remove` (churn in the port, the mock and every adapter for a name). Read
`Rollback` in this contract as "take the configuration back", whenever it is called.

**What a provider must therefore guarantee, and what is still open.** `Rollback(ref)` must work on a configuration that has been live for
months (it is not limited to a configuration whose test just failed), including while a customer's traffic is on it. **The provider's
confirmation of this is not yet obtained** (no real provider is selected; the mock accepts any `ref`). It is a go-live condition of the
real adapter, recorded here so it cannot be forgotten: the provider confirms in writing that `Rollback` of a long-completed activation
is supported and says how long it takes (so the 8 s call deadline of section 5 can be checked against it), and contract test 7 below
passes in its sandbox.

**Operator action when a deactivation cannot reach the provider.** A deactivation that keeps failing with a transient error is retried up
to the consumer's ceiling and then dead-lettered (`q.service.activation.dlq`); it stays `requested` and the resumer goes on retrying it, so
while the budget (`SERVICE_ACTIVATION_RETRY_BUDGET`, 6h) lasts the delete service order does not end and the termination order's
fulfilment stays `inProgress`. The operator finds it with
`GET /tmf-api/productOrderingManagement/v4/productOrder?kind=termination&fulfilmentState=open&createdBefore=<an hour ago>` (Order
Management, scope `order:read:any`) and fixes the provider: the resumer then completes the deactivation by itself. Once the budget is used
up the deactivation is recorded as failed, `evt.service.deactivation.failed` is published and the delete service order fails and keeps its
resources, so the operator acts on that event (and on the failed order), not only on the dead letter. Replaying a dead-lettered message
(shovel it from `q.service.activation.dlq` back to `q.service.activation`) is only useful within the budget, and is safe because `Rollback`
is idempotent; if the configuration was in fact removed by hand, the replay completes at once.

## 3. Idempotency

The port documents (`ports.go:65-68`) that both calls are idempotent on the activation's external
id: a command is retried after a transient failure and a second replica may apply it again.

- `Apply` with an `externalId` already applied must return the **same** `ref` and change nothing.
  It must not create a second configuration or fail with "already exists".
- `Test` is a read and may be repeated.
- `Rollback` of a `ref` already rolled back, or unknown, must succeed (nothing to do).
- The provider must honour the key for at least the retry window of a command (hours, see
  section 5) and should keep it for the life of the configuration.

## 4. Errors and mapping

| Provider outcome | Adapter returns | Platform behaviour |
|---|---|---|
| Configuration refused for a definite reason (invalid parameter, no capacity, port not available) | `Apply`: `fmt.Errorf("%w: <reason>", domain.ErrRejected)` (`domain.go:56`) | Activation recorded as failed (rejected), reason text kept (at most 256 characters), `evt.service.activation.failed` published; not retried (`activation.go:115-118`) |
| Test ran and failed | `Test`: `TestResult{Passed:false, Detail}`, no error | Rollback is called, activation recorded as failed with `Detail` (`activation.go:129-130`) |
| Unreachable, timeout, 5xx, throttled, unknown | any other error (not wrapping `ErrRejected`) | Command is retried by the consumer (`activation.go:119-121`); once the retry budget (section 5) is used up the activation fails as unavailable |
| Rollback failure | `Rollback`: any error | Logged, activation recorded with `rolledBack=false`; not retried |
| Rollback of a terminated product's configuration refused | `Rollback`: `fmt.Errorf("%w: <reason>", domain.ErrRejected)` | Deactivation recorded as failed (`evt.service.deactivation.failed`), the delete service order fails and keeps its resources; not retried |
| Rollback of a terminated product's configuration, provider unreachable | `Rollback`: any other error | Command retried by the consumer and the resumer; once the retry budget (section 5) is used up the deactivation fails as unavailable (`evt.service.deactivation.failed`) and the delete service order keeps its resources |

The reason in `ErrRejected` is shown to staff and stored, so it must not contain personal data or
secrets. A provider must not use `ErrRejected` for a transient condition: that would fail the
customer's activation for good.

## 5. Timeouts and retries

- The adapter sets a per-call deadline from configuration. Recommended: `Apply` 10 s, `Test` 10 s,
  `Rollback` 8 s (28 s in all). The whole command must finish inside the consumer's message
  timeout of 30 s (`services/service-activation/cmd/server/main.go:48`), so the three calls
  together must not exceed it unless that timeout is raised. These are recommendations, not current
  behaviour.
- Retries are made by the platform, not by the adapter: a non-`ErrRejected` error fails the
  command and the shared consumer redelivers it (a permanent failure, an invalid command, is
  dead-lettered at once, `handler/commands.go:35-48`). An adapter may retry inside a call only
  within its deadline and only on safe, idempotent operations.
- The ceiling and the dead-letter handling are those of `pkg/rabbitmq`; the contract does not
  restate them. Beyond the consumer's few retries, the service's **retry budget** (`SERVICE_ACTIVATION_RETRY_BUDGET`, 6h) and
  its resumer keep retrying a command that stays `requested` and then fail the activation or deactivation
  (`network unavailable, gave up retrying`); see the service's ARCHITECTURE.md s.10.

## 6. Authentication and authorization

`nms.HTTP` sends `Authorization: Bearer <SERVICE_ACTIVATION_NMS_TOKEN>` when the token is set (mutual TLS or client credentials
are a deployment choice of the provider; a refused credential, 401/403, is a transient error, never a refusal of the customer's
order). The mock has none. A real adapter authenticates to the provider with the
provider's scheme (mutual TLS or OAuth 2.0 client credentials recommended), with credentials from
configuration and the secret store (`docs/PRODUCTION_SECRETS.md`). The platform is one client
identity per environment, authorised only for activation of the services in scope.

## 7. Service levels and limits

To be agreed with the provider and recorded here. Recommended minimum service levels the
platform design assumes: availability sufficient for order completion (a provider outage delays activations, it
does not lose them, because commands are retried); `Apply` p95 under 10 s; at least 10 concurrent
requests; payload limits as in section 2.1; a throttled call is answered so the adapter can tell
it from a refusal (for example HTTP 429 with Retry-After) and treat it as transient.

## 8. Versioning

The provider versions its API (path or header). The adapter pins one major version. Additive
changes (new optional response fields) must not break the adapter; a removed or changed field is a
new major version, announced at least 6 months before the old one is switched off. The platform
adds request fields only as optional.

## 9. Personal data

None. The request carries service and order identifiers and technical characteristics. The
installation address, if a characteristic carries it, is a service location and is sent only when
the specification needs it.

## 10. Test double and contract test

The mock (`nms/mock.go`) applies every configuration and passes every test except those it is told
to fail: patterns in `SERVICE_ACTIVATION_MOCK_FAIL_APPLY` and `SERVICE_ACTIVATION_MOCK_FAIL_TEST`
(`cmd/server/main.go:257`) match a command whose `externalId` or `serviceSpecification.id` contains
them (`mock.go:47-54`). `Apply` returns `mock-nms:<externalId>` (`mock.go:61`), so a repeat gets
the same `ref`. `Rollback` succeeds, except for a `ref` containing a pattern of `SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK`
(`cmd/server/main.go:258`), which it refuses with `ErrRejected` (`mock.go:74-81`). Use only in tests and staging.

A real adapter must pass a contract test, run against the mock and, in staging, against the
provider's sandbox. It is `TestNetworkContract` in `services/service-activation/internal/adapter/nms/contract_test.go`, run today
against the mock and against `nms.HTTP` over an in-memory fake NMS; a new adapter adds itself there:

1. `Apply` twice with the same `externalId` returns the same `ref`, and the provider holds one
   configuration.
2. `Apply` of a command the provider refuses returns an error for which
   `errors.Is(err, domain.ErrRejected)` holds, with a non-empty reason.
3. `Apply` with the provider unreachable (closed port) or slower than the deadline returns an
   error for which `errors.Is(err, domain.ErrRejected)` is false, within the deadline.
4. `Test` on a configured `ref` returns `Passed` and a `Detail`; on a deliberately broken
   configuration it returns `Passed=false` and no error.
5. `Rollback` of a configured `ref` succeeds; a second `Rollback` of the same `ref` succeeds.
6. A cancelled context makes every call return promptly.
7. `Rollback` of a `ref` whose configuration was applied long ago, passed its test and is in use (a sandbox configuration that is not
   freshly applied) succeeds and the configuration is gone afterwards; this is the termination's take-down (section 2.3).

Rule 5 matters beyond tidiness: the apply runs outside the database transaction, so a replica that rolls a configuration back after
a failed test may be overtaken by another that is still applying it, which re-creates it under the same reference. The use case
then rolls the reference back again, so `Rollback` of a reference that is gone must succeed (`ports.Network`).

## 11. Not implemented by the current mock

- Any network call, authentication, timeout or deadline handling (it ignores the context).
- Transient failures: the mock never returns a non-`ErrRejected` error, so the retry path is
  exercised only by unit tests with other doubles.
- A real `Rollback`: it holds no configuration, so idempotent rollback and the
  `RolledBack=false` case are not exercised against it.
- Idempotency by provider state: its `ref` is derived from the id, not looked up.
- Rate limiting, concurrency limits, versioning.
- Refusal to run in production: nothing stops `SERVICE_ACTIVATION_MOCK_*` configuration or the
  mock itself from being deployed to production. The adapter is chosen in code
  (`cmd/server/main.go:254-262`), not by configuration.

## 12. The wire protocol of `nms.HTTP`

Base URL from `SERVICE_ACTIVATION_NMS_URL`, version `v1` in the path (section 8). JSON bodies, bearer token if configured. A token is only accepted with an `https` base URL, or `http` to a loopback host (`localhost`, `127.0.0.1`, `::1`). An external id or reference that is empty, `.` or `..` is refused (`ErrRejected`) without a call, and an apply answered with such a `ref` is unusable (transient).

| Call | Request | Success | Refusal (`ErrRejected`) | Anything else |
|---|---|---|---|---|
| Apply | `PUT /v1/configurations/{externalId}` `{profile, parameters{name: value}, externalId, serviceOrderId, itemId, sagaId?}` | 200 or 201 `{"ref": "<1-256 chars>"}` | 400, 409, 422 with `{"detail": "<reason>"}` (one line, cut at 200 characters) | transient |
| Test | `POST /v1/configurations/{ref}/tests` | 200 `{"passed": bool, "detail": "..."}` | none: a failed test is `passed:false` | transient |
| Rollback | `DELETE /v1/configurations/{ref}` | 200, 202, 204, or 404 (already gone) | 400, 409, 422 | transient |

The apply is keyed by the external id in the URL, so a repeat is the same resource (idempotent, section 3). `profile` and the
parameter names come from the specification's template (`SERVICE_ACTIVATION_NMS_TEMPLATES_FILE`); a characteristic the template does
not rename is sent under its own name; a specification with no template is refused without a call. Transient means a connection
error, a timeout, 408, 429, any 5xx, 401/403 (a credential to fix, not a refusal of the order), any other unexpected status and a
malformed or oversized-reference answer: the call is retried inside its deadline (`SERVICE_ACTIVATION_NMS_ATTEMPTS`, backoff
doubling from 200ms) and then returned as an error for the command to be retried. Transport errors are reduced to their cause so
a log line or failure reason never repeats the URL.
