# NMS provider contract

Port: `Network` at `services/service-activation/internal/core/ports/ports.go:42` and
`ServiceTester` at `ports.go:58`. Mock: `services/service-activation/internal/adapter/nms/mock.go:18`
(`Mock`, implementing both, asserted at `mock.go:23-26`).
Status: the mock is for test and staging only.

## 1. Purpose and caller

Service Activation consumes the activation command for one RFS item of a service order. It asks the
network management system to configure the service (`Apply`), asks for a post-activation service
test (`Test`), and takes the configuration back when the test fails (`Rollback`). The calls are made
by `execute` in `services/service-activation/internal/usecase/activation.go:81-107`. One adapter
type usually implements both ports, but they may be separate providers.

## 2. Operations

### 2.1 Apply (`ports.go:46`)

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

### 2.2 Test (`ports.go:61`)

Runs the post-activation service test of the service configured as `ref`.

Request: the same `ActivationRequest` and `ref`.
Response (`ports.TestResult`, `ports.go:52`): `passed` (bool), `detail` (string; the platform keeps at
most 512 characters, `domain.go:45`).

A test that ran and failed is a normal response with `passed=false` and a `detail`. An error means
the test could not run.

### 2.3 Rollback (`ports.go:48`)

Takes the configuration `ref` back after a failed test. No response data. It is called only after
`Test` returned `passed=false`. A rollback that fails is logged and recorded
(`RolledBack=false` (`domain.go:123`) on the activation, `activation.go:99-103`); the configuration then stays on the
network and an operator must remove it, so a provider should make rollback reliable.

## 3. Idempotency

The port documents (`ports.go:39-41`) that both calls are idempotent on the activation's external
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
| Configuration refused for a definite reason (invalid parameter, no capacity, port not available) | `Apply`: `fmt.Errorf("%w: <reason>", domain.ErrRejected)` (`domain.go:56`) | Activation recorded as failed (rejected), reason text kept (at most 256 characters), `evt.service.activation.failed` published; not retried (`activation.go:84-87`) |
| Test ran and failed | `Test`: `TestResult{Passed:false, Detail}`, no error | Rollback is called, activation recorded as failed with `Detail` (`activation.go:97-106`) |
| Unreachable, timeout, 5xx, throttled, unknown | any other error (not wrapping `ErrRejected`) | Command is retried by the consumer (`activation.go:88-90`); at the retry ceiling it is dead-lettered |
| Rollback failure | `Rollback`: any error | Logged, activation recorded with `rolledBack=false`; not retried |

The reason in `ErrRejected` is shown to staff and stored, so it must not contain personal data or
secrets. A provider must not use `ErrRejected` for a transient condition: that would fail the
customer's activation for good.

## 5. Timeouts and retries

- The adapter sets a per-call deadline from configuration. Recommended: `Apply` 10 s, `Test` 10 s,
  `Rollback` 8 s (28 s in all). The whole command must finish inside the consumer's message
  timeout of 30 s (`services/service-activation/cmd/server/main.go:148`), so the three calls
  together must not exceed it unless that timeout is raised. These are recommendations, not current
  behaviour.
- Retries are made by the platform, not by the adapter: a non-`ErrRejected` error fails the
  command and the shared consumer redelivers it (a permanent failure, an invalid command, is
  dead-lettered at once, `handler/commands.go:35-48`). An adapter may retry inside a call only
  within its deadline and only on safe, idempotent operations.
- The ceiling and the dead-letter handling are those of `pkg/rabbitmq`; the contract does not
  restate them.

## 6. Authentication and authorization

Not implemented today (the mock has none). A real adapter authenticates to the provider with the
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
(`cmd/server/main.go:139`) match a command whose `externalId` or `serviceSpecification.id` contains
them (`mock.go:45-52`). `Apply` returns `mock-nms:<externalId>` (`mock.go:59`), so a repeat gets
the same `ref`. `Rollback` always succeeds (`mock.go:63`). Use only in tests and staging.

A real adapter must pass a contract test, run against the mock and, in staging, against the
provider's sandbox:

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
  (`cmd/server/main.go:139`), not by configuration.
