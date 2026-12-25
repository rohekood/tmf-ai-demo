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
* **Address id** (`domain.IDCodec`): the service keeps no address table, so the id of a valid
  address carries the address, **sealed**: the JSON of the address encrypted and authenticated
  with AES-256-GCM, under keys derived (HMAC-SHA-256) from the secret `GEO_ADDRESS_ID_KEY`, and
  written as unpadded base64url. **Format**: `base64url(version || nonce || ciphertext || tag)`;
  `version` is one byte (currently `1`) and is bound to the seal as additional data, so it
  cannot be relabelled. An id of an unknown version, and an id of the first sealed format
  (which had no version byte), is unknown (404), and so is an id longer than `MaxIDLen`
  (6540 characters, a little above the longest id a valid address can have, 6528: every field at 200 runes that JSON
  escapes to six bytes), which is refused before any base64 or AES work. A new format takes the
  next version number, and that version must derive a new SIV key or include the version byte
  in the nonce HMAC input (today the HMAC covers only the address, so two versions would share a
  nonce for the same address). A (key, nonce) pair must never repeat across versions: AES-GCM
  nonce reuse, here with different additional data, leaks the GHASH authentication key and
  enables forgery. The id is deterministic (the GCM nonce is an HMAC of the
  address, a synthetic IV), so one address always has one id and the id reveals only that
  equality. Consequences: street and number (personal data) never appear in URLs, access logs or
  proxies, whatever those record; nobody without the secret can read an id or mint one for an
  address that was not validated (a forged, altered, truncated or foreign id fails
  authentication and is unknown, 404); replicas with the same secret retrieve each other's ids.
  Only the holder of the secret can recover the address (the service itself does, on GET): the id
  is opaque, not one-way. **Malformed ids**: the id is not a UUID, so the platform's canonical-UUID
  path rule (appointment, agreement) does not apply here; the rule is "opaque id, anything that is
  not an id this service sealed is 404" (a UUID in any spelling included), with no database or
  use case work beyond the codec's own checks. A one-way id needs a stored register (`gap-025-geo-address-persistence`).
  **Compatibility**: the first version issued the plain base64url JSON of the address as id;
  those ids are no longer accepted (404). Nothing stores them: qualification, the BFF and the
  cart and order snapshots pass the address by value (`query.gis.geography.check`, `place`) and
  never keep a geographicAddress id. Rotating the secret likewise invalidates every id issued
  under the old one; anyone who stores ids must re-validate after a rotation. The version-less
  sealed ids of the earlier revision of this slice were never released and are 404 too.

## 2. REST API (`internal/adapter/handler`)
| Method and path | Result |
|-----------------|--------|
| `POST /tmf-api/geographicAddressManagement/v4/geographicAddressValidation` | 201 `GeographicAddressValidation`. Body `{"submittedGeographicAddress": {"streetName","streetNr","city","postcode","country"}}`. `validationResult` is `success` (with `validGeographicAddress`, carrying `id` and `href`; `submittedGeographicAddress` echoes the address **normalized** (trimmed), not as submitted) or `fail` (with `validationFailures`, a non-TMF extension: `[{field, reason}]`). The validation resource has **no `href`**: it is not stored, so no GET could serve it (a dangling href is worse than none). An invalid address is still a 201: the validation ran and failed. A missing or non-JSON body is a 400. `partial` and `provideAlternative` are not supported yet. |
| `GET /tmf-api/geographicAddressManagement/v4/geographicAddress/{id}` | 200 `GeographicAddress` for an id a successful validation returned, 404 otherwise. |
| `POST /tmf-api/serviceQualificationManagement/v4/checkServiceQualification` | 201 `CheckServiceQualification`, state `done`, answered synchronously. Body `{"serviceQualificationItem": [{"id", "service": {"serviceSpecification": {"id"}, "place": [{"role", "streetName", ...}]}}]}` (1 to 20 items, the first `place` of an item is its address). Each item gets `qualificationResult` `qualified` (with `serviceCharacteristic` `zoneId` and `technology`) or `unqualified` (with `eligibilityUnavailabilityReason` `[{code, label}]`, codes `INVALID_ADDRESS` or `OUT_OF_FOOTPRINT`). The specification is echoed, not evaluated: feasibility depends on the address only. Not stored, so it has **no `href`** and there is no `GET` on a check; both come with stored checks (`gap-025-geo-address-persistence`). |

Errors are the TMF error body `{code, reason, message, status}`. The API is unauthenticated and
cluster-internal like the other order-to-cash services; authentication follows
`gap-010-backend-scope-enforcement` and is tracked in `gap-025-geo-address-api-auth`.

## 3. Geography query (RabbitMQ)
Qualification's `rpc.NewGISClient` sends `query.gis.geography.check` to `ex.domain.market` with a
reply-to; the service consumes it on `q.geo.address.rpc` (queue, dead-letter exchange and queue are in
`scripts/rabbitmq/definitions.json`; the binding is made by the consumer at start, so a broker
running without this service queues nothing for it). The request is `{"address": {street, number,
city, zip}, "requestId"}`; the reply keeps the `mock-gis` shape, `{"inFootprint", "zoneId",
"technology"}`, plus `reason` when the address is not in the footprint. An invalid address (or a payload that is not
JSON) is answered as not in the footprint, with `reason: INVALID_ADDRESS`, which qualification
reports as unqualified. Qualification keeps only the boolean `inFootprint`: the `reason`
(`INVALID_ADDRESS` vs `OUT_OF_FOOTPRINT`) is **dropped** there and both show as "Address outside
service area" (carrying it through is `gap-025-qualification-gis-reason`). A query without a reply destination is dead-lettered; a failed reply is
retried (the check only reads).

**Qualification is unchanged**: same query, same answer fields. Which provider answers is decided by
which one runs (docker compose: `geo-address` by default, `mock-gis` under `--profile mock-gis`).
**Never both**: each gets its own copy of every query and the first reply wins, so a
`GEO_UNSERVED_CITIES` unlike the mock's would make answers nondeterministic. The service guards
this itself (`internal/adapter/peerguard`): after its consumer is up it asks the broker (passive
declare) whether mock-gis's queue `q.mock.gis.rpc` has a consumer, at start and every 5 s, and
returns `peerguard.ErrPeerActive` (non-zero exit, so the container restarts and keeps refusing)
if it does. The mock may be started either before or after: the later of the two sees the other.
A broker error during the check is not a conflict (it is retried), but a check that cannot run
at start fails the start. Other providers (a future gazetteer service) must use the same
convention or be added to the guard.

## 4. Layout and configuration
Hexagonal: `internal/core/domain` (rules), `internal/core/ports`, `internal/usecase`,
`internal/adapter/handler` (HTTP and RPC), `internal/adapter/peerguard` (single GIS provider),
`cmd/server` (wiring). Probes come from `pkg/health`
(`/healthz`, `/readyz`, `/health`; readiness is the broker connection and the consumer, there is no
database).

| Variable | Meaning |
|----------|---------|
| `RABBITMQ_URL` | Broker (default `amqp://guest:guest@localhost:5672/`) |
| `HTTP_PORT` | REST and probe port (default 8080) |
| `GEO_UNSERVED_CITIES` | Cities outside the footprint (default `Nowhere`) |
| `GEO_ADDRESS_ID_KEY` | Secret (at least 16 bytes) that seals the address ids. Share it between replicas; keep it in a secret store. Unset: a random key per start and a warning, so ids do not outlive the process. `docker-compose.yml` defaults it to a fixed, public, **dev-only** literal so ids survive restarts of the dev stack; never use it outside compose, and charts must supply a real secret |

## 5. Not in this slice
Persistent addresses, a real gazetteer, TMF673 `partial`/`provideAlternative` and a stored,
retrievable `checkServiceQualification` (`gap-025-geo-address-persistence`), API authentication
(`gap-025-geo-address-api-auth`), the reason in qualification's constraint
(`gap-025-qualification-gis-reason`), the Helm chart and cluster deployment
(`gap-025-geo-address-chart`; it must provide `GEO_ADDRESS_ID_KEY` from a secret).
