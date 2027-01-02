# Field workforce management (WFM) provider contract

Port: `Workforce` (`services/appointment/internal/core/ports/ports.go:140`). Stand-in:
`StandIn` (`services/appointment/internal/adapter/workforce/standin/standin.go:27`).
Status: the stand-in is a test double, for test and staging only. Production runs a real
provider's adapter; `APPOINTMENT_WFM_PROVIDER` selects the adapter and the service refuses the
stand-in when `APP_ENV=production` (section 10).

Every citation in this document has the form `` `Symbol` (`path:line`) `` and is checked by a
script against the code (the report of the task that wrote it names it).

## 1. Purpose and caller

The field workforce management system (WFM) is the external system of record for the people who do
field visits: which technicians exist, when they work (shifts), where they work (coverage areas),
and what happens to a job once it is handed over. It is built, run and owned outside this
repository.

The only caller is the Appointment service (`services/appointment`). It talks to the WFM in four
situations:

* **Search**: `SearchTimeSlots` (`SearchTimeSlots`, `services/appointment/internal/usecase/scheduling.go:140`) reads the
  roster with `Technicians` and offers a slot when at least one technician can take it and holds
  no appointment of the platform in it.
* **Booking, reschedule and reassignment** (`Book`, `services/appointment/internal/usecase/scheduling.go:195`;
  `moveTo`, `services/appointment/internal/usecase/scheduling.go:393`; `AssignTechnician`,
  `services/appointment/internal/usecase/scheduling.go:450`): the technician is read again with
  `TechnicianForBooking` just before the change commits, then the work order is handed over with
  `Dispatch` inside the same database transaction (`services/appointment/internal/usecase/scheduling.go:230`).
* **Cancellation** (`Cancel`, `services/appointment/internal/usecase/scheduling.go:254`): `CancelDispatch`
  withdraws the work order in the cancel transaction (`CancelDispatch`, `services/appointment/internal/usecase/scheduling.go:294`).
* **Status** (inbound): the WFM tells the platform that a visit started or finished, section 2.6.

The platform keeps its own booking record, the guard against a technician being booked twice in a
slot (a unique key in the appointment database), and the events other services consume
(`evt.workorder.completed` is consumed by Order Management, `HandleWorkOrderCompleted`,
`services/order-management/internal/adapter/handler/rabbitmq_handler.go:173`). The WFM is
authoritative for who exists and when they can work; the platform is authoritative for which slots
it has promised to customers.

## 2. Operations

All outbound operations take a `context.Context`; the adapter enforces the deadline of section 5
and honours cancellation. Reads are idempotent by nature; `Dispatch` and `CancelDispatch` are
idempotent by key (section 3). Checks and changes of different work orders may run concurrently.

### 2.1 Technicians (`Technicians`, `services/appointment/internal/core/ports/ports.go:137`)

Returns every technician the provider offers, ordered by id, with the availability in force. Called
once per slot search and once per booking without a requested technician. An empty list is a valid
answer (nothing can be offered).

Technician (`Technician`, `services/appointment/internal/core/domain/availability.go:134`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| id | string | yes | 1-32 characters, letters, digits, `.`, `_`, `-`, starting with a letter or digit (`ValidTechnicianID`, `services/appointment/internal/core/domain/availability.go:28`); unique; stable for the life of the technician, because appointments keep it |
| name | string | yes | 1-100 characters (`maxNameLength`, `services/appointment/internal/core/domain/availability.go:18`); shown to operators only, never sent to customers or events |
| shifts | list of shift | no | weekly recurring windows; none means the technician is never offered |
| areas | list of string | no | coverage areas, see below; none means the technician covers no place |

Shift (`Shift`, `services/appointment/internal/core/domain/availability.go:32`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| weekday | integer | yes | 0 Sunday to 6 Saturday, in UTC |
| start | integer | yes | minutes since midnight UTC, 0 to 1439 |
| end | integer | yes | minutes since midnight UTC, above start, at most 1440 (midnight at the end of the day) |

An area is a city or a postcode, lower case, without white space, at most 64 characters
(`maxAreaLength`, `services/appointment/internal/core/domain/availability.go:17`), or `*` for everywhere
(`AnyArea`, `services/appointment/internal/core/domain/availability.go:14`). A request that names no place is covered only by a technician covering
`*`. A slot is takeable when it lies inside one shift of its weekday (UTC) and the place is covered.
Shift times are UTC: the provider converts its local schedule, including daylight saving time, to
UTC before it answers. The platform validates what it reads (`Validated`,
`services/appointment/internal/core/domain/availability.go:142`); an adapter must not return a technician that fails it.

### 2.2 Technician (`Technician`, `services/appointment/internal/core/ports/ports.go:139`)

Returns one technician by id. An id the provider does not have is `domain.ErrNotFound`
(`ErrNotFound`, `services/appointment/internal/core/domain/domain.go:52`). It must return what `Technicians` lists for the same id.

### 2.3 TechnicianForBooking (`TechnicianForBooking`, `services/appointment/internal/core/ports/ports.go:145`)

Same request and answer as 2.2, for the last check before a booking, reschedule or reassignment
commits: the platform asks "can this technician still take the slot?" on the answer. It is called
inside the platform's transaction. An adapter whose roster is local (the stand-in) holds the entry
stable until the transaction ends. An external provider returns its current answer; it is not
asked to lock anything. If the provider changes a shift between this read and the commit, the
booking stands and the provider learns of it by the dispatch of the same transaction (section 2.4),
which it may refuse with `domain.ErrSlotUnavailable`.

### 2.4 Dispatch (`Dispatch`, `services/appointment/internal/core/ports/ports.go:150`)

Hands a work order to the provider, or replaces the version it holds. Called when an appointment is
booked, rescheduled or its technician changed, before the platform's transaction commits, so a
failure undoes the change.

Request (`DispatchRequest`, `services/appointment/internal/core/ports/ports.go:104`, built by `dispatchOf`,
`services/appointment/internal/usecase/scheduling.go:571`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| workOrderId | string | yes | the platform's UUID of the work order; the idempotency key |
| appointmentId | string | yes | the platform's UUID of the appointment |
| technicianId | string | yes | an id the provider offered; the technician it must give the job to |
| workType | string | yes | `installation`, the only value today (`WorkTypeInstallation`, `services/appointment/internal/core/domain/domain.go:30`); a provider ignores values it does not know only if it can still do the job |
| start, end | timestamp | yes | ISO 8601 UTC, the booked slot, `end` after `start`; a slot of the platform's grid (two hours, from 08:00 UTC, Monday to Friday today) |
| customerId | string | no | opaque customer id; empty when the booking named none |
| orderId | string | no | opaque product order id |
| placeId | string | no | opaque geographic address id |
| place | city, postcode | no | the coarse area the booking named, as given; the provider needs it only for coverage |
| updatedAt | timestamp | yes | ISO 8601 UTC, the time of this version of the work order; later versions have a later time |

The answer is empty on success. The outcomes: accepted (nothing returned), `domain.ErrSlotUnavailable`
(`ErrSlotUnavailable`, `services/appointment/internal/core/domain/domain.go:55`) when the technician cannot take the slot (unknown
to the slot's shift, covers another area, already booked in the provider), a validation error
(`Invalid`, `services/appointment/internal/core/domain/domain.go:81`) for an unknown technician or a request that breaks the table above (empty id, a slot that
does not end after it starts), or an error wrapping `domain.ErrWorkforceUnavailable` (section 4).
On `ErrSlotUnavailable` a booking without a requested technician tries the next technician; with a
requested one the customer sees a conflict.

### 2.5 CancelDispatch (`CancelDispatch`, `services/appointment/internal/core/ports/ports.go:153`)

Withdraws the work order from the provider. Called when the appointment is cancelled. A work order
the provider does not hold, or has already had withdrawn, succeeds. The only request field is the
`workOrderId`.

### 2.6 Inbound: status of the visit

The provider reports what happens in the field by calling the platform, not the other way round:

`PATCH /tmf-api/workOrderManagement/v4/workOrder/{workOrderId}` with
`Content-Type: application/merge-patch+json` and the body `{"state": "inProgress"}` when the
technician has started the visit, then `{"state": "completed"}` when it is done. The handler is
`services/appointment/internal/adapter/handler/handler.go:381` (`ChangeWorkOrderState`), the use case
`ChangeWorkOrderState` (`services/appointment/internal/usecase/scheduling.go:667`). Rules, from `Transition`
(`Transition`, `services/appointment/internal/core/domain/domain.go:135`):

* A visit starts before it is completed: `completed` on a work order that is not `inProgress` is a
  409.
* **Neither can happen before the slot starts.** A request whose time (the platform's clock) is
  before `start` of the slot is a 409 (`services/appointment/internal/core/domain/domain.go:149`, `Before`).
  The first instant of the slot is allowed. The provider reports real visits, which are never
  early; if it must report an early start it asks for the appointment to be rescheduled.
  This also holds for an order that is already `inProgress` with a slot still ahead (the clock
  went back, or it was started before the rule existed): after the upgrade it cannot complete
  until its slot starts (`TestChangeWorkOrderState_InProgressWithAFutureSlotCannotComplete`).
* Repeating the current state is a 200 that changes and publishes nothing: reporting twice is safe.
* A completed or cancelled work order stays as it is (409 for any other target).
* Completing the work order completes the appointment and publishes `evt.workorder.completed` once.
* The time recorded is the platform's clock at the time of the request, not a time the provider
  sends.

Availability is not pushed: the platform reads it with `Technicians` when it needs it.
The endpoint needs a bearer token of the platform's issuer carrying the scope `workorder:update:any`
(`gap-025-appointment-api-auth`): no token or an invalid one is a 401, a token without the scope is a 403.
Section 6 says how the provider authenticates.

## 3. Idempotency

* **Dispatch** is keyed by `workOrderId`. The first request creates the job. A later request with
  the same key replaces the job when its `updatedAt` is not older than the one the provider holds,
  and is accepted without effect when it is older (a late retry must not roll a job back). The
  provider keeps the key for the life of the job and at least 90 days after it is completed or
  withdrawn, so a late redelivery is still recognized. An exact repeat returns success.
* **CancelDispatch** is keyed by `workOrderId` and succeeds however often it is repeated and
  whether or not the provider holds the job.
* **Reads** have no key; the same question gets the same answer until the provider's data changes.
* **Status updates** (inbound) are idempotent by the work order's current state (section 2.6).
* The platform dispatches inside a database transaction. If the transaction fails to commit after
  the provider accepted, the provider holds a job the platform has no record of. The platform
  does not compensate in that window; the provider treats a job for an appointment it never hears
  about again (no status, no later version) as stale after the retention above. This is a known
  gap (section 11).

## 4. Errors and mapping

| Provider outcome | Port result | Class |
|---|---|---|
| technician list or entry returned | the list or entry | answer |
| unknown technician id in `Technician`, `TechnicianForBooking` | `domain.ErrNotFound` | definite |
| `Dispatch` accepted, or an older version ignored | no error | answer |
| `Dispatch`: technician cannot take the slot or place, or is already booked there | `domain.ErrSlotUnavailable` | definite, nothing recorded |
| `Dispatch`: unknown technician, or a request that breaks section 2.4 | a validation error (`domain.IsValidation`) | definite |
| `CancelDispatch`: work order held, already withdrawn, or never seen | no error | answer |
| any other 4xx (a contract or data error: the provider rejected what the platform guarantees valid), 429 | an error wrapping `domain.ErrWorkforceUnavailable` (`ErrWorkforceUnavailable`, `services/appointment/internal/core/domain/domain.go:63`), never the customer ids | transient for the platform: an operator fixes the cause |
| 5xx, timeout, connection failure | an error wrapping `domain.ErrWorkforceUnavailable` | transient |
| 2xx with a body that is not an answer (a technician that fails validation, a missing id) | an error wrapping `domain.ErrWorkforceUnavailable` | transient |
| cancelled context | the context's error (`context.Canceled` or `context.DeadlineExceeded`) | transient |

**Definite** outcomes (`ErrNotFound`, `ErrSlotUnavailable`, a validation error) are final: the
platform records nothing and tells the caller. A **transient** outcome has the same effect on the
platform's data (the transaction rolls back: no appointment, no event) and is answered to the
caller as 503 (`ErrWorkforceUnavailable`, `services/appointment/internal/adapter/handler/handler.go:553`); the
caller tries again. The use case never retries a failed call itself, so a transient error reaches
the customer unless the adapter's own retry (section 5) absorbed it. An error from the provider is
never passed to the customer; the handler logs it and answers a fixed message.

`domain.ErrNotSupported` (`ErrNotSupported`, `services/appointment/internal/core/domain/domain.go:70`) is not a provider outcome: it is the use case saying
the technician admin API does not exist when the adapter owns the roster elsewhere (501, `ErrNotSupported`,
`services/appointment/internal/adapter/handler/handler.go:556`).

An error must never carry a customer id, order id or place. The adapter strips them before it
wraps a provider's message.

## 5. Timeouts and retries

The platform needs, and recommends as the contract of an adapter:

* **Per call:** the adapter enforces a deadline, recommended at 2 seconds for `Technicians`,
  `Technician` and `TechnicianForBooking`, and 5 seconds for `Dispatch` and `CancelDispatch`.
  `Dispatch` runs while the platform holds a database transaction (row locks on the technician and
  the appointment), so it is the call that must be bounded tightly. The whole of a request must fit
  inside the 10-second timeout the customer-facing back end uses for the appointment service
  (`appointmentTimeout`, `services/self-service/bff/internal/transport/http/me_appointment_handlers.go:25`).
* **Ceiling in the use case:** the platform does not rely on the adapter for that bound. Every
  `Dispatch` and `CancelDispatch` made inside a transaction (`boundedWFM`,
  `services/appointment/internal/usecase/scheduling.go:523`; used by `dispatch` and `cancelDispatch`
  in `Book`, `Cancel`, `moveTo` and `AssignTechnician`) runs under a context with a deadline,
  5 seconds by default (`DefaultWorkforceTimeout`, `services/appointment/internal/usecase/scheduling.go:61`),
  set with `APPOINTMENT_WFM_TIMEOUT` (a positive Go duration such as `3s`; anything else stops the
  start, `readWorkforceConfig`, `services/appointment/cmd/server/workforce.go:93`). A call
  still running at the deadline is cut off and the write fails as `domain.ErrWorkforceUnavailable`
  (503, `workforceUnavailable`), whatever error the adapter returned for its cancelled context: the
  transaction rolls back, so no appointment, work order, status change or event is kept and the
  row locks are released. A deadline of the caller's own context is not rewritten, and a refusal
  (`ErrSlotUnavailable`) or an unavailable error the adapter returned itself keeps its meaning.
  An adapter must therefore honour a cancelled context (section 10). The deadline is a ceiling:
  an adapter's own, shorter deadline is still recommended. Tests: `TestWorkforceCalls_AreCutOffByTheDeadlineAndTheTransactionRollsBack`
  (`services/appointment/internal/usecase/workforce_test.go`).
* **Retries:** the adapter retries, at most once and immediately, a connection failure or a 502,
  503 or 504, within the same deadline budget; `Dispatch` and `CancelDispatch` are safe to retry
  because they are idempotent. It does not retry other errors. The use case retries nothing.
* **At the ceiling:** the change is not made and the caller is told 503. No fallback is invented:
  a booking is never confirmed without the provider's acceptance, and a cancellation is never
  recorded while the provider still holds the job.
* A circuit breaker in the adapter is recommended so a provider that is down does not hold every
  booking for the full deadline; it is not part of the port.

The stand-in enforces none of these (section 11).

## 6. Authentication and authorization

Outbound, the appointment service authenticates to the provider service to service: mutual TLS or
an OAuth 2.0 client-credentials token, whichever the provider offers. The credential comes from
configuration and the secret store (`docs/PRODUCTION_SECRETS.md`), is read at start, and rotating
it needs a restart or a reload the adapter documents. It is never logged. The service needs read
access to technicians and write access to the work orders it dispatches, and nothing else.

Inbound, the provider authenticates to the platform with a service credential: a client-credentials
bearer token of the platform's issuer carrying `workorder:update:any` (`gap-025-appointment-api-auth`,
`docs/architecture/API_AUTH.md`). Until the role model (`gap-010-jwt-roles-scopes-authorization`)
grants that scope, an Auth0 administrator grants it to the provider's client by hand. The provider
may update only the state of work orders it was given.

The stand-in has no credential: it reads the service's own database.

## 7. Service levels and limits

The platform needs from the WFM (a target for the provider agreement, not measured here):

* availability of 99.9% for `Dispatch` and `Technicians`: a booking fails when the WFM does, and
  there is no queue that would let the booking wait;
* latency of p95 below 500 ms and p99 below 2 s per call;
* throughput of 20 calls per second sustained, 100 per second burst (one search per customer
  visit to the booking step, one dispatch per booking);
* payload: a roster answer under 1000 technicians and 1 MB; a dispatch under 2 KB;
* a rate limit, if the provider has one, answers 429 with `Retry-After`; the adapter treats it as
  transient and the customer is asked to try again.

## 8. Versioning

The contract is version 1. Changes are additive: a new optional field in the roster (a skill, a
home depot) or in a dispatch (a priority, a contact reference), or a new optional status. A
provider adds a field first; the platform ignores fields it does not know. Removing or renaming a
field, or changing its meaning, is a new major version, announced 6 months ahead, with both
versions served in parallel for the notice period. The version is part of the provider's endpoint
path or media type, chosen by the adapter's configuration, not negotiated per call. A new
`workType` is additive but the platform dispatches only `installation` until its booking flow
learns another.

## 9. Personal data

The dispatch carries opaque ids only (`customerId`, `orderId`, `placeId`) and the coarse place (a
city and a postcode, no street): no name, contact or street address. The technician's name crosses
the boundary the other way and stays inside the platform's admin view. The provider may keep a
dispatch for the length of the job and its own audit (at most 90 days after completion); it must
not use the ids to build a customer list. The platform logs ids only
(`docs/interfaces/external/README.md`, conventions). A real visit needs the customer's address and
contact: the provider obtains them from its own link to the order, by `orderId`, under its own
data protection terms; this contract does not carry them.

**Erasure of a customer** (`docs/architecture/PERSONAL_DATA.md` section 4, `services/appointment/docs/ARCHITECTURE.md`
section 9). When the platform erases a customer it withdraws the dispatch of every visit that has not happened, with
`CancelDispatch` (section 2.5), so the provider no longer holds the customer id, order id and place of a live job. A
job that is completed or was already withdrawn is not touched: the contract has no operation that erases or
anonymises a job, so the provider's own retention (at most 90 days after completion, above) bounds what it keeps.
A provider adapter that stores the ids longer than that must offer an erase operation first (follow-up
`real-gdpr-erasure-appointment-followups`).

## 10. Test double and contract test

### Adapter selection

`APPOINTMENT_WFM_PROVIDER` names the adapter. Unset or `standin` it is the stand-in, the only
adapter there is; any other value stops the start (`readWorkforceConfig`,
`services/appointment/cmd/server/workforce.go:93`). With `APP_ENV=production` (or `prod`) the stand-in is
refused too, unless `APPOINTMENT_WFM_ALLOW_STANDIN=true` says it is meant (a pilot on a crew kept
in the table), and then a warning is logged at every start. The choice is read and checked before
the database or the broker is opened (`readWorkforceConfig`, `services/appointment/cmd/server/workforce.go:93`). A real adapter
is one more case in `readWorkforceConfig` and one more constructor next to `standin.New`
(`defaultProviders`, `services/appointment/cmd/server/workforce.go:39`).

Two settings exist for the stand-in only: `APPOINTMENT_STANDIN_SEED_CREW=true` loads the fixture
crew (`DefaultCrew`, `services/appointment/internal/adapter/workforce/standin/standin.go:44`) into an empty crew table,
and `APPOINTMENT_STANDIN_CLOCK_OFFSET` (a duration) moves the service's clock forward so a smoke
run can reach the start of a slot (section 2.6). Both are refused with `APP_ENV=production` (or
`prod`) even when the stand-in is allowed: a shifted clock books and completes visits at the wrong
time, and the seed would put the fixture technicians `TECH-001` and `TECH-002` on real visits.

**Databases that ran the earlier migrations.** Migrations `000001` and `000005` used to insert
`TECH-001` and `TECH-002`; they no longer do, but a database that already applied them keeps both
rows (nothing is deleted: appointments and work orders reference them). When a real WFM is
configured the operator must remove or rename them, so no visit is booked on a fixture technician
that the provider does not know. The foreign keys have no cascade and an id is never rewritten, so
by hand: reassign or complete their appointments first, delete their rows in `technician_shifts`
and `technician_areas` (`WHERE technician_id IN ('TECH-001', 'TECH-002')`), then delete the rows in
`technicians`; if appointments or work orders (even completed ones) still reference a technician,
that row cannot go: keep it for the history, without shifts and areas it is never offered. The
service does not do this itself.

### The stand-in

The stand-in answers from the service's own database. `Technicians`, `Technician` and
`TechnicianForBooking` read the `technicians`, `technician_shifts` and `technician_areas` tables (the
booking read takes the row `FOR SHARE`). `Dispatch` accepts a request when the technician exists and
can take the slot and the place, and remembers it in memory with the ordering rule of section 3
(`Dispatch`, `services/appointment/internal/adapter/workforce/standin/standin.go:77`). `CancelDispatch` forgets
the job. The technician admin API (`/tmf-api/workOrderManagement/v4/technician`) writes the
tables; it is part of the stand-in, not of the contract.

### Test double expectations

A test double of the WFM, in an environment shared with other teams or a staging environment, is
expected to:

1. pass the contract test below, which fixes the behaviour of the port;
2. honour a cancelled context and a deadline in every call;
3. be idempotent as in section 3, including ignoring an older `updatedAt`;
4. let a test make any call fail with a transient error, a definite refusal, or a delay, so the
   platform's rollback and the 503 can be exercised; recommended: a delay up to 5 seconds and a
   failure rate settable between 0 and 100% (recommendations, not requirements);
5. offer at least two technicians with the same coverage, so a refusal of one has a next candidate
   (recommended: two technicians, Monday to Friday 08:00 to 16:00 UTC, area `*`, as `DefaultCrew`);
6. not start before the application is told it is staging: a double never runs in production
   (the platform refuses it, above).

### Contract test

`Check` (`services/appointment/internal/core/ports/workforcecontract/contract.go:32`, and `Run` for a `*testing.T`) is the
test every adapter must pass. It is given the adapter and a `Fixture`
(`Fixture`, `services/appointment/internal/core/ports/workforcecontract/contract.go:19`): the id of a technician the provider offers, an id it
does not, a valid work order for that technician, and a work order for a technician who cannot take
its slot. It checks that:

1. `Technicians` returns at least one technician, valid, ordered by id, without a repeated id, and
   including the fixture technician;
2. `Technician` and `TechnicianForBooking` return what the list holds for that id, and
   `domain.ErrNotFound` for an unknown id;
3. `Dispatch` of the valid work order succeeds, succeeds again (idempotent), accepts a newer
   version, and accepts an older version without error (that the older version is also *ignored*
  cannot be contract-tested: the port has no read-back, so the check sees only "no error". The
  stand-in's own test, `standin_test.go`, proves the held version is kept; a real adapter must
  prove it in its own tests);
4. `Dispatch` of the work order for the technician who cannot take the slot is
   `domain.ErrSlotUnavailable`;
5. `Dispatch` to an unknown technician, without a work order id, or with a slot that does not end
   after it starts, is a validation error;
6. `CancelDispatch` succeeds for a held work order, again for the withdrawn one, and for one the
   provider never saw;
7. every method fails with the context's error once the context is cancelled.

The stand-in passes it over an in-memory roster (`TestStandInPassesTheWorkforceContract`,
`services/appointment/internal/adapter/workforce/standin/standin_test.go:75`), and the contract test is itself tested: an adapter
that breaks each rule is reported (`TestABrokenAdapterIsCaught`,
`services/appointment/internal/core/ports/workforcecontract/contract_test.go:117`). A real adapter's tests call `workforcecontract.Run` with the
provider's sandbox and a fixture from the sandbox's data; staging runs the same test against the
sandbox. The contract test does not cover timeouts, retries, authentication or rate limits
(section 11); the adapter's own tests do.

## 11. Not implemented by the current stand-in

* **No external WFM:** there is no adapter that calls a provider. `APPOINTMENT_WFM_PROVIDER`
  accepts only `standin`. Writing the adapter is the work that follows an agreed provider API.
* **Timeouts, retry and circuit breaker (section 5):** none in the stand-in. Its calls are database
  queries and map operations; the use case's own ceiling (`APPOINTMENT_WFM_TIMEOUT`) bounds the
  ones made inside a transaction, the stand-in's `Technicians` reads are bounded only by the
  caller's context.
* **Authentication (section 6), rate-limit handling and service levels (section 7):** none.
* **Provider error mapping (section 4):** only database errors exist; they are returned as is.
  `domain.ErrWorkforceUnavailable` is never produced by the stand-in: nothing in the stand-in can
  be transiently unavailable apart from its database.
* **A durable dispatch:** the stand-in remembers dispatched work orders in memory only; a restart
  forgets them, and no later request is affected. A provider holds them durably.
* **A provider that refuses a slot for its own reasons** (a technician booked elsewhere, on leave,
  out of parts): the stand-in refuses only a technician outside a shift or an area.
* **Status from the field by the provider:** nothing calls the status endpoint (section 2.6) except
  a person or a test; the stand-in has no technician application, and it never initiates a
  completion.
* **Change initiated by the provider:** a technician who falls ill, a reassignment or a
  reschedule the provider asks for, a visit that fails or finds nobody at home, actual start and
  end times. The platform's status model has `inProgress` and `completed` only, and records its own
  clock time.
* **Availability pushed to the platform:** the platform reads it when it needs it. A change of a
  shift reaches searches at once but does not reach a booking already made.
* **Skills, travel time, holidays, leave, time zones:** none. The roster is weekly windows in UTC.
* **Compensation of an accepted dispatch whose transaction did not commit (section 3):** none.
* **The stand-in ships in the service image:** it is compiled into the production binary and only
  the start-up refusal (section 10) keeps it out of production. Limiting mock images to test and
  staging is `gap-028-mock-images-ci`.
