# GIS provider contract

Port: `services/geo-address/internal/core/ports/ports.go:67` (`GIS`). Stand-in:
`services/geo-address/internal/adapter/gis/standin.go:16` (`StandIn`).
Status: the stand-in is a test double, for test and staging only. Production runs a real
provider's adapter; `GEO_GIS_PROVIDER` selects the adapter and the service refuses the stand-in
when `APP_ENV=production` (section 10).

## 1. Purpose and caller

The GIS (geographic information system) is the external system of record for where the network
is: which addresses it serves, in which zone, and with which access technology. It is built, run
and owned outside this repository.

The only caller is the Geographic Address service (`services/geo-address`). It asks the GIS in two
situations, both through `ports.GIS`:

* **Feasibility** (`usecase.Address.CheckFeasibility`, `services/geo-address/internal/usecase/address.go:113`):
  a valid, normalized address is asked about with `Coverage`. This serves the TMF645
  `CheckServiceQualification` REST call and the geography query qualification sends over RabbitMQ
  (`services/geo-address/internal/adapter/handler/rpc.go:51`). The answer becomes the
  feasibility: served with zone and technology, or not served with a reason. A service
  specification's technology requirement is applied afterwards by the platform
  (`AssessService`, `services/geo-address/internal/usecase/address.go:138`), not by the GIS.
* **Completeness** (`usecase.Address.Validate`, `services/geo-address/internal/usecase/address.go:53`): when a valid address has no
  house number, `StreetRanges` says which numbers exist on the street. If a house number is
  needed to place the address, the validation is `partial` and lists up to
  `domain.MaxAlternatives` (5, `services/geo-address/internal/core/domain/partial.go:10`) candidates.

The platform validates and normalizes the address before it asks (`domain.Validate`,
`services/geo-address/internal/core/domain/address.go:51`), so the GIS never sees an invalid address
and is not asked to validate one. The GIS is not asked for postcodes, address ids or geocodes: the
address register (`ports.Register`) issues the ids.

This is not the geography query on RabbitMQ (`ex.domain.market`, `q.geo.address.rpc`): that is the
platform's own interface, qualification to geo-address. `ports.GIS` is geo-address to the external
system behind it.

## 2. Operations

Both operations are reads, take a `context.Context`, and are idempotent.

### 2.1 Coverage (`services/geo-address/internal/core/ports/ports.go:72`)

Says whether the network serves an address. Called once per feasibility check; checks are
independent and may run concurrently.

Request (`domain.Address`, `services/geo-address/internal/core/domain/address.go:23`), valid and
normalized (surrounding whitespace trimmed by `Normalize`, `services/geo-address/internal/core/domain/address.go:38`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| street | string | yes | 1-200 characters (`maxFieldLen`, `services/geo-address/internal/core/domain/address.go:16`) |
| number | string | no | at most 200 characters; free text such as `12`, `12a`, `12-14`; empty when the caller gave none |
| city | string | yes | 1-200 characters |
| zip | string | no | 3-10 characters, letters, digits, space, hyphen (`zipPattern`, `services/geo-address/internal/core/domain/address.go:21`) |
| country | string | no | at most 200 characters; free text as supplied, not an ISO 3166 code |

The stand-in decides on city, street and number only. A provider may use every field, and must
not require one the platform does not guarantee (zip, country and number can be empty).
Comparison of names is the provider's business, but the platform does not normalize case,
diacritics or abbreviations: `Hauptstr.` and `Hauptstrasse` reach the GIS as written.

Response (`domain.Serviceability`, `services/geo-address/internal/core/domain/gazetteer.go:13`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| served | bool | yes | true when the network can serve the address |
| zone | string | when served | non-empty, opaque, at most 50 characters (the stand-in's column); it is the `zoneId` of the qualification answer |
| technology | string | when served | non-empty, at most 50 characters, access technology, upper case by convention (`GPON`, `FTTH`, `VDSL`); compared case-insensitively against `GEO_SPEC_TECHNOLOGIES` |
| reason | string | when not served | `OUT_OF_FOOTPRINT`, the only value defined (`services/geo-address/internal/core/domain/footprint.go:15`) |

An address the network does not serve is a normal answer (`served=false`), never an error. When
served, `reason` is empty; when not served, `zone` and `technology` are empty. The platform
reports any reason other than `OUT_OF_FOOTPRINT` as `OUT_OF_FOOTPRINT` (`services/geo-address/internal/usecase/address.go:126-130`), because
its REST label and qualification know no other; a finer reason is an additive change (section 8).

### 2.2 StreetRanges (`services/geo-address/internal/core/ports/ports.go:67`)

Lists the house-number ranges the GIS holds for a street. Called only for a valid address with no
house number, once per `Validate`.

Request: the same address; only city and street matter, number is empty.

Response, a list of `domain.Range` (`services/geo-address/internal/core/domain/partial.go:21`),
order not significant, at most 1000 entries (the stand-in's bound; a provider returns the
ranges that fit, the platform lists five candidates):

| Field | Type | Required | Constraint |
|---|---|---|---|
| whole | bool | yes | true for an entry covering the whole street; then from and to are ignored |
| from, to | integer | when not whole | 0 or more, `from <= to`, both inclusive |
| parity | string | yes | `all`, `odd` or `even`: the side of the street the numbers are on |

A street the GIS does not know is an empty list with no error. A street with a whole-street entry
is never partial, whatever its number.

## 3. Idempotency

Both operations are reads. There is no idempotency key. Asking again about the same address gives
the same answer unless the GIS's data changed in between; the platform does not cache an answer
(qualification caches the platform's reply, `services/qualification/internal/adapter/rpc/cached_gis_client.go`),
so a provider sees every check. Because a check only reads, a redelivered query is safe to
repeat and the consumer redelivers on any error (`services/geo-address/internal/adapter/handler/rpc.go:62-64`).

## 4. Errors and mapping

| Provider outcome | Port result | Class |
|---|---|---|
| address served | `Serviceability{Served: true, Zone, Technology}` | answer |
| address not served | `Serviceability{Reason: OUT_OF_FOOTPRINT}`, no error | answer, definite |
| street unknown to `StreetRanges` | empty list, no error | answer, definite |
| provider 4xx for a valid address (a contract or data error: it rejected what the platform guarantees valid) | an error wrapping the status and the provider's error code, never the address | transient for the platform: the message is retried, an operator fixes the cause |
| 5xx, timeout, connection failure, cancelled context | an error (a cancelled context returns `ctx.Err()`) | transient |
| 2xx with a body that is not an answer (missing zone or technology when served, unknown parity) | an error | transient |

The use case wraps an adapter error as `look up GIS: ...` (`services/geo-address/internal/usecase/address.go:120`) and returns it; the
REST API answers 500 `internal error`, and the geography query handler returns the error so the
broker redelivers (`services/geo-address/internal/adapter/handler/rpc.go:62-64`). There is no definite error: the port has no "recorded, not
retried" outcome because a failed check records nothing.

An error must never carry the address (street, number, city are personal data). The stand-in's
PostgreSQL adapter already strips parameters from its errors (`services/geo-address/internal/adapter/repository/gazetteer.go:36`).

## 5. Timeouts and retries

* **Per call:** the adapter enforces a deadline of 2 seconds per `Coverage` and per `StreetRanges`
  call, below the 30-second message timeout of the consumer
  (`services/geo-address/cmd/server/main.go:200`). It also honours the caller's context.
* **Retries:** the adapter makes at most one immediate retry of a connection failure or a 502,
  503 or 504, within the same deadline budget; it does not retry other errors. Beyond that the
  error goes to the caller, and for the geography query the broker redelivers.
* **At the ceiling:** the REST call answers 500; the query stays queued until the GIS answers or
  the message reaches the dead-letter queue (`scripts/rabbitmq/definitions.json`). No fallback
  answer is invented: an address the GIS could not be asked about is never reported as served or
  not served.
* A circuit breaker in the adapter is recommended so a down GIS does not hold every request for
  the full deadline; it is not part of the port.

The stand-in enforces none of these (section 11).

## 6. Authentication and authorization

Authentication is between the geo-address service and the GIS, service to service: mutual TLS or
an OAuth 2.0 client-credentials token, whichever the provider offers. The credential comes from
configuration and the secret store (`docs/PRODUCTION_SECRETS.md`), is read at start, and rotating
it needs a restart or a reload the adapter documents. It is never logged. The service needs read
access to coverage and street data only. The stand-in has no credential: it reads the service's own
database.

## 7. Service levels and limits

The platform needs from the GIS (a target for the provider agreement, not measured here):

* availability of 99.9% for `Coverage`: a check fails when the GIS does, and qualification cannot
  tell the customer anything else;
* latency of p95 below 500 ms and p99 below 2 s per call;
* throughput of 50 calls per second sustained, 200 per second burst (a qualification per page
  view, plus validation traffic);
* payload: a request is one address, under 1 KB; a `StreetRanges` answer under 1000 entries;
* a rate limit, if the provider has one, answers 429 with `Retry-After`; the adapter treats it
  as transient and the query is redelivered after the delay.

## 8. Versioning

The contract is version 1. Changes are additive: a new optional response field (for example a
finer `reason`, a download speed, a lead time), or a new optional request field. A provider adds
a field first; the platform ignores fields it does not know. Removing or renaming a field, or
changing its meaning, is a new major version, announced 6 months ahead, with both versions
served in parallel for the notice period. The version is part of the provider's endpoint path
or media type, chosen by the adapter's configuration, not negotiated per call. A new reason value
is additive but the platform maps it to `OUT_OF_FOOTPRINT` until its REST label and qualification
learn it (`gap-025-qualification-gis-reason` carries the reason through qualification).

## 9. Personal data

An address is personal data. It crosses the boundary in every call, and nothing else about the
customer does: no name, customer id, order id or contact. The provider may keep the request only
as long as needed to answer and for its own audit (at most 30 days); it must not use it to build a
customer list. The platform logs no address (`docs/interfaces/external/README.md`, conventions).

## 10. Test double and contract test

### Adapter selection

`GEO_GIS_PROVIDER` names the adapter. Unset or `standin` it is the stand-in, the only adapter there
is; any other value stops the start (`services/geo-address/cmd/server/gis.go:20`). With
`APP_ENV=production` the stand-in is refused too, unless `GEO_GIS_ALLOW_STANDIN=true` says it is
meant (a pilot on loaded table data), and then a warning is logged at every start. A real adapter
is one more case in `checkGISProvider` and one more constructor in `services/geo-address/cmd/server/main.go:176`.

### The stand-in

The stand-in (`internal/adapter/gis/standin.go`) answers from the service's own data: the cities
in `GEO_UNSERVED_CITIES` are not served, and every other address is served with the zone and
technology of its `gazetteer_ranges` entry (`services/geo-address/internal/adapter/repository/gazetteer.go:16`,
loaded by `scripts/seed/seed-gazetteer.sh`), and an address the table has no entry for is not
served (strict, the default since the owner decision of 2026-12-26); only with
`GEO_GAZETTEER_STRICT=false` (the opt-in lenient mode) does it get `ZONE_A` and `GPON`. The mode is a stand-in behaviour; it lives in
`NewStandIn` and `parseStrict` (`services/geo-address/cmd/server/main.go`) only, so changing it does not
touch the port or the use case. A real GIS has no "default zone": an address it does not know is
not served.

### Contract test

`services/geo-address/internal/core/ports/giscontract/contract.go:31` (`Check`, and `Run` for a
`*testing.T`) is the test every adapter must pass. It is given the adapter and a `Fixture` of four
addresses the provider is known to answer (`services/geo-address/internal/core/ports/giscontract/contract.go:19`): one served, one not served, one
street with ranges, one unknown street. It checks that:

1. a served address is `Served` with a non-empty zone and technology and no reason;
2. asking again gives the same answer;
3. an unserved address is an answer, not an error, with reason `OUT_OF_FOOTPRINT` and no zone or
   technology;
4. a known street returns ranges whose parity is `all`, `odd` or `even` and whose bounds are
   ordered and not negative;
5. an unknown street returns no ranges and no error;
6. both operations fail with the context's error once the context is cancelled.

The stand-in passes it over an in-memory table
(`services/geo-address/internal/adapter/gis/standin_test.go`) and over the PostgreSQL gazetteer
(`services/geo-address/internal/adapter/repository/gazetteer_test.go`). A real adapter's tests call
`giscontract.Run` with the provider's sandbox and a fixture from the sandbox's data; staging runs
the same test against the sandbox. The contract test does not cover timeouts, retries, auth or
rate limits (section 11); the adapter's own tests do.

## 11. Not implemented by the current stand-in

* **No external GIS:** there is no adapter that calls a provider. `GEO_GIS_PROVIDER` accepts only
  `standin`. Writing the adapter is the work that follows an agreed provider API.
* **Timeouts, retry and circuit breaker (section 5):** none. The stand-in's calls are database
  queries bounded only by the caller's context.
* **Authentication (section 6) and rate-limit handling (section 7):** none.
* **Provider error mapping (section 4):** only a database error exists; it is returned as is,
  without the address.
* **Footprint by geography:** the stand-in decides by city name and street entry. It has no
  coordinates, polygons, postcode areas or planned-build dates, and it serves a city unless it is
  listed as unserved.
* **A reason other than `OUT_OF_FOOTPRINT`:** the stand-in has no other reason. Carrying a reason
  through qualification is `gap-025-qualification-gis-reason`.
* **Default zone for an unknown street (lenient mode):** a stand-in behaviour a real GIS must not
  copy; see section 10.
* **Data freshness:** the table is loaded by an operator and never refreshed; a provider's data
  changes under the platform and an answer may change between two checks.
* **The stand-in ships in the service image:** it is compiled into the production binary and only
  the start-up refusal (section 10) keeps it out of production. Limiting mock images to test and
  staging is `gap-028-mock-images-ci`.
