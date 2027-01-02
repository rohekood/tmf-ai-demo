# Cross-service contract tests

A message one service publishes and another consumes (an event, a command, an RPC request or
reply) is a contract. Tested only against each side's own mock, the two sides can drift apart and
stay green: CS-F1 (the saga id the BFF sent was not the one POCV stored) and CS-F4 (the catalog
published `productOffering`, the cart read another shape) both did. A contract test makes both
sides read **one shared JSON fixture**, so a change on one side fails the other side's test.

## Decision: JSON fixtures plus a stdlib helper, not shared structs

- **One fixture per message** in `testdata/contracts/<area>/<message>.json`, with realistic values.
- **A helper package, `tmf/pkg/contract`** (stdlib only, no `go.mod` change in any module):
  `Fixture` loads a fixture from any package depth; `AssertSameShape` compares a produced payload
  with a fixture by key path and JSON type; `Shape` / `DiffShape` are the same comparison for
  callers that want the differences.
- **Rejected: shared payload structs in `pkg/`.** Both services would import the same type, so a
  renamed field changes both at once and nothing fails: it hides exactly the drift the test is
  for. It would also couple every service's domain model to `pkg`, against the rule that services
  are independent (`docs/ARCHITECTURE.md` s.2). The wire format, not a Go type, is the contract.
- **Rejected: JSON Schema.** It needs a validator dependency in `tmf/pkg` (a `go.sum` change in
  every module, `scripts/check-modules-standalone.sh`), and the human-readable description of each
  message already lives in `docs/interfaces/*.json`; a fixture is the executable example of it.

## What each side asserts

| Side | Test does | Fails when |
|------|-----------|------------|
| Producer | builds the payload with the real production code (HTTP handler, publisher) and calls `contract.AssertSameShape(t, "<area>/<message>.json", payload)` | a key is renamed, dropped, added or changes JSON type |
| Consumer | feeds `contract.Fixture(t, ...)` to the real handler and asserts what it did with it; where the consumer owns every key, it also decodes with `DisallowUnknownFields` | the consumer stops reading a key the fixture carries, or reads one it does not |

Optional keys get their own fixture (`....referred.json`), so each variant is pinned. Where one
fixture can serve both variants, the producer test lists the optional key paths instead
(`AssertSameShapeOptional(t, name, payload, "orderId")`): those keys may be absent from the payload
or present without being in the fixture, and a key present on both sides must keep its type.

## What the shape comparison cannot see

`AssertSameShape` compares key paths and JSON types, exactly. Know its limits:

- **Arrays merge their elements.** Every element contributes to one `list[]` path, so a key that
  only some elements carry counts as present, and the count of elements does not matter.
- **An empty array in a fixture pins nothing below it.** A producer that fills it is reported as
  `unexpected list[]`. Give the fixture at least one realistic element; for an `omitempty` array or
  object use a variant fixture, or list the paths below it as optional.
- **An `omitempty` field absent from the fixture is reported as unexpected when the producer sets
  it**, and one the fixture carries is reported missing when the producer leaves it out. Either
  add a fixture per variant or list the field as optional, as above. A field that is not optional
  must be in the fixture.
- **Key case is only checked on the producer side.** `encoding/json` matches keys
  case-insensitively, so a consumer that decodes `{"sagaID": ...}` into a `json:"sagaId"` field
  succeeds (`DisallowUnknownFields` does not object either). A case-only rename (`sagaId` to
  `sagaID`) is therefore caught by the producer's `AssertSameShape` (a missing and an unexpected
  key) and not by the consumer's decode; keep the producer test for every contract you pin.
  `TestShape_Limits` in `pkg/contract` pins each of these behaviours.

## Pinned contracts

| Message | Fixture | Producer test | Consumer test |
|---------|---------|---------------|---------------|
| `cmd.order.checkout.submit` (BFF to POCV), approved and referred | `saga/cmd.order.checkout.submit[.referred].json` | `services/self-service/bff/internal/transport/http/saga_contract_test.go` | `services/pocv/internal/adapter/handler/checkout_contract_test.go` |
| `query.pocv.saga.get` request (BFF to POCV) | `saga/query.pocv.saga.get.json` | same BFF test | same POCV test |
| `evt.catalog.offering.created` (catalog to cart) | `catalog/offering.created.json` | `services/product-catalog-management/internal/adapter/publisher/outbox_publisher_test.go` | `services/shopping-cart/internal/adapter/handler/rabbitmq_handler_test.go` |
| saga status reply (POCV to BFF to UI): completed, failed (rejected review), failed (declined payment) | `saga/reply.pocv.saga.status.{completed,failed-rejected,failed-payment-declined}.json` | POCV `saga_id_contract_test.go` (completed and running sagas) and `core/domain/saga_test.go` (failed sagas) | BFF `order_saga_contract_test.go`, UI `OrderStatusRedirect.contract.test.tsx` |

## How to add a contract test

1. Write `testdata/contracts/<area>/<message>.json`: the real message, every key the producer
   sends. Add a second fixture for each variant that changes the key set.
2. Producer module: in a test that drives the real code to the publish point (capture the payload
   the handler hands to the publisher), call `contract.AssertSameShape`.
3. Consumer module: in a test, give `contract.Fixture` to the real handler and assert the effect.
4. Mutate a field in the producer, then in the consumer, and see the tests fail; revert.
5. Add the row to the table above and, if the message is in `docs/interfaces/`, make sure its
   description agrees with the fixture.

`pkg/contract` finds `testdata/contracts` from its own source path, so the test needs no relative
path. A module's tests that load a fixture require the workspace (or the repository) checkout, as
the existing fixtures already did.
