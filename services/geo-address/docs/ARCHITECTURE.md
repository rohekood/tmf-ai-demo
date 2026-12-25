# Architecture: Geographic Address Service

## Overview
The Geographic Address service answers two questions about a service location: **is this a valid
address** (TMF673 Geographic Address Management) and **can the service be delivered there**
(technical feasibility, TMF645 Service Qualification). It replaces `mock-gis` as the GIS provider
of the qualification flow (`docs/design/02_qualification_flow.md`, `docs/ANALYSIS.md` s.2.1 and
s.2.4; owner answer D to Q1 on `gap-025-order-to-cash-scope`). This is the **first slice**:
rule-based and stateless.

* It owns **no database**. Validation is a set of rules (section 1) and the footprint is
  configuration, so the service scales horizontally with nothing to migrate.
* It speaks **REST** to TMF clients (section 2) and **RabbitMQ request-reply** to qualification
  (section 3), on one HTTP port (`HTTP_PORT`, default 8080) shared with the probes.

## 1. Model (`internal/core/domain`)
* **Address**: `street`, `number`, `city`, `zip`, `country` (the JSON qualification already sends).
  Fields are trimmed before use.
* **Validation**: `street` and `city` are required; `number`, `zip` and `country` are optional; a
  `zip` that is present must be 3 to 10 letters, digits, spaces or hyphens (starting and ending with
  a letter or digit); no field is longer than 200 characters. Every failure is reported, not just
  the first.
* **Footprint**: the network serves every city **except** the unserved ones
  (`GEO_UNSERVED_CITIES`, comma-separated, case-insensitive, default `Nowhere`, the city `mock-gis`
  refuses, so both providers answer the demo alike). A served address gets zone `ZONE_A` and
  technology `GPON`, the values `mock-gis` answers.
* **Feasibility** of an address: invalid -> not feasible (`INVALID_ADDRESS`); valid but in an
  unserved city -> not feasible (`OUT_OF_FOOTPRINT`); otherwise feasible.
* **Address id**: the service keeps no address table, so the id of a valid address is the address
  itself, JSON-encoded as unpadded base64url. Any replica can therefore retrieve what another
  validated. An id that does not decode to a normalized, valid address is unknown (404).

## 2. REST API (`internal/adapter/handler`)
| Method and path | Result |
|-----------------|--------|
| `POST /tmf-api/geographicAddressManagement/v4/geographicAddressValidation` | 201 `GeographicAddressValidation`. Body `{"submittedGeographicAddress": {"streetName","streetNr","city","postcode","country"}}`. `validationResult` is `success` (with `validGeographicAddress`, carrying `id` and `href`) or `fail` (with `validationFailures`, an extension: `[{field, reason}]`). An invalid address is still a 201: the validation ran and failed. A missing or non-JSON body is a 400. `partial` and `provideAlternative` are not supported yet. |
| `GET /tmf-api/geographicAddressManagement/v4/geographicAddress/{id}` | 200 `GeographicAddress` for an id a successful validation returned, 404 otherwise. |
| `POST /tmf-api/serviceQualificationManagement/v4/checkServiceQualification` | 201 `CheckServiceQualification`, state `done`, answered synchronously. Body `{"serviceQualificationItem": [{"id", "service": {"serviceSpecification": {"id"}, "place": [{"role", "streetName", ...}]}}]}` (1 to 20 items, the first `place` of an item is its address). Each item gets `qualificationResult` `qualified` (with `serviceCharacteristic` `zoneId` and `technology`) or `unqualified` (with `eligibilityUnavailabilityReason` `[{code, label}]`, codes `INVALID_ADDRESS` or `OUT_OF_FOOTPRINT`). The specification is echoed, not evaluated: feasibility depends on the address only. Not stored, so there is no `GET` on a check yet. |

Errors are the TMF error body `{code, reason, message, status}`. The API is unauthenticated and
cluster-internal like the other order-to-cash services (platform-wide scope enforcement is
`gap-010-backend-scope-enforcement`).

## 3. Geography query (RabbitMQ)
Qualification's `rpc.NewGISClient` sends `query.gis.geography.check` to `ex.domain.market` with a
reply-to; the service consumes it on `q.geo.address.rpc` (queue, dead-letter exchange and queue are in
`scripts/rabbitmq/definitions.json`; the binding is made by the consumer at start, so a broker
running without this service queues nothing for it). The request is `{"address": {street, number,
city, zip}, "requestId"}`; the reply keeps the `mock-gis` shape, `{"inFootprint", "zoneId",
"technology"}`, plus `reason` when the address is not in the footprint. An invalid address (or a payload that is not
JSON) is answered as not in the footprint, with `reason: INVALID_ADDRESS`, which qualification
reports as unqualified. A query without a reply destination is dead-lettered; a failed reply is
retried (the check only reads).

**Qualification is unchanged**: same query, same answer fields. Which provider answers is decided by
which one runs (docker compose: `geo-address` by default, `mock-gis` under `--profile mock-gis`;
never both, each would answer every query).

## 4. Layout and configuration
Hexagonal: `internal/core/domain` (rules), `internal/core/ports`, `internal/usecase`,
`internal/adapter/handler` (HTTP and RPC), `cmd/server` (wiring). Probes come from `pkg/health`
(`/healthz`, `/readyz`, `/health`; readiness is the broker connection and the consumer, there is no
database).

| Variable | Meaning |
|----------|---------|
| `RABBITMQ_URL` | Broker (default `amqp://guest:guest@localhost:5672/`) |
| `HTTP_PORT` | REST and probe port (default 8080) |
| `GEO_UNSERVED_CITIES` | Cities outside the footprint (default `Nowhere`) |

## 5. Not in this slice
Persistent addresses and a real gazetteer (`gap-025-geo-address-followups`), the Helm chart and
cluster deployment (`gap-025-geo-address-chart`), a stored, retrievable `checkServiceQualification`.
