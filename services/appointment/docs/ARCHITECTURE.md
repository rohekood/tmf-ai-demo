# Architecture: Appointment and Work Force Management Service

## Overview
Appointment Management (TMF646) offers and books the time slots of the field technicians, and Work
Force Management (TMF697) holds the field work order each booking creates (`docs/ANALYSIS.md`
s.2.1 and s.2.5; owner answer D to Q1 on `gap-025-order-to-cash-scope`). One service hosts both
APIs: a work order exists only because an appointment booked it, and the booking, the work order
and their events must commit together, which one database gives for free.

This is the **first slice plus cancel, reschedule, per-technician availability and work order
reassignment** (`gap-025-appointment-followups`, `gap-025-appointment-technician-availability`,
`gap-025-appointment-workorder-assign`): search the
free slots (those a technician on shift in the area can take), book one without ever double-booking a technician, get the work order the booking
creates, complete it (which publishes the completion event), and cancel or reschedule the
appointment. The demo BFF now offers and books slots for a customer's own order (section 7); the booking events have no consumer.

Northbound interface: REST (TMF Open APIs, like `service-catalog`), authenticated with a bearer token
(`pkg/apiauth`, section 2, `gap-025-appointment-api-auth`). Southbound: events through the transactional outbox, and
the **field workforce management system (WFM)**, an external system reached through the
`ports.Workforce` port (section 8; contract `docs/interfaces/external/wfm.md`).

## 1. Model (`internal/core/domain`)
* **Calendar** (`Calendar`): the rule that generates the bookable slots. Slots are computed, never
  stored: every weekday (Monday to Friday), four two-hour windows from 08:00 UTC, for 14 days from
  now (`DefaultCalendar`). A slot in the past, off the grid, on a weekend or beyond the horizon is
  not bookable.
* **Technician**: `id`, `name`, weekly **shifts** and **coverage areas**. The roster belongs to the
  workforce system (section 8); the stand-in keeps it in this service's tables and the migrations
  seed none (schema only). A slot is free
  for a technician when it lies inside one of their shifts, they cover the requested place (a request naming none is covered only by `*`) and
  they hold no live appointment in it (section 6, "Technician availability"). The calendar stays
  the outer limit: shifts narrow the grid, they cannot add slots to it.
* **Place** (`city`, `postcode`): the coarse area a search or booking names. Never a street address.
* **Appointment** (TMF646): a technician, one slot, a `status` (`confirmed` at booking,
  `completed` once the work order completes, `cancelled` when cancelled) and the opaque references `customerId`, `orderId`
  (the product order) and `placeId` (the geographic address id). **The service stores and logs no
  name and no street address**, only these ids.
* **WorkOrder** (TMF697): created with the appointment, same technician and slot, `category`
  `installation`, `state` `acknowledged`; moves to `inProgress`, then `completed`
  (`WorkOrder.Transition`), or `cancelled` (only by cancelling the appointment, `WorkOrder.Cancel`).
  **Completing needs `inProgress` first**: `acknowledged` to `completed` is
  refused (409). **Neither starting nor completing is possible before the slot starts**
  (`now < ScheduledStart`: 409, in `WorkOrder.Transition`; the first instant of the slot is allowed). Repeating the current state is a no-op (so completing twice publishes one event);
  leaving `completed` is refused (409); any other target state is a 400.

## 2. REST API (`internal/adapter/handler`)
| Method and path | Meaning |
| --- | --- |
| `POST /tmf-api/appointment/v4/searchTimeSlot` | TMF646 SearchTimeSlot. Body `requestedTimeSlot[0].validFor {startDateTime, endDateTime}` (both optional: default now to the 14-day horizon; only the first requested slot is searched) and optionally `relatedPlace {city, postcode}` (extension attributes: only slots a technician covering that city or postcode can take; **without them only technicians covering `*` count**, an area-only technician is never offered). Answers 201 with `availableTimeSlot[].validFor`: the slots with a free technician (on shift, covering the place, not booked), in time order. Stateless: the search is not stored. |
| `POST /tmf-api/appointment/v4/appointment` | Books `validFor` (must be exactly one offered slot, 400 otherwise). Optional `relatedParty` with role `technician` (a specific one) and `customer`, `relatedEntity` with role `productOrder`, `relatedPlace.id` (the opaque address id, stored, never decoded) and `relatedPlace.city`/`postcode` (the area the technician must cover; stored on the appointment). 201 with the appointment (status `confirmed`, `relatedEntity` role `workOrder` pointing at the work order). **400** when no technician is on shift and covering the place in that slot (it was never offered); **409** when the slot is no longer available, or the requested technician cannot take it (off shift, not covering the place, or an area-only technician when no place is named), or lost the shift or area between the check and the booking. |
| `PATCH /tmf-api/appointment/v4/appointment/{id}` | `application/merge-patch+json` (or JSON). **Cancel**: `{"status":"cancelled"}`. **Reschedule**: `{"validFor":{startDateTime,endDateTime}}` (exactly one offered slot, optional `relatedParty` role `technician` to ask for one; the technician must be on shift in the new slot and cover the place the appointment was booked for). 200 with the appointment. Both at once, any other status or an empty patch: 400; a slot taken meanwhile, a completed appointment, a started (inProgress) or cancelled one that is rescheduled: **409**. Repeating a cancel is a 200 that changes and publishes nothing. |
| `GET /tmf-api/appointment/v4/appointment[/{id}]` | Read; list filters `relatedEntity.id` (product order id), `relatedParty.id` (customer id) and `status`, `offset`/`limit` (default 100, max 500), `X-Total-Count`. |
| `GET /tmf-api/workOrderManagement/v4/technician[/{id}]` | **Admin extension, not TMF** (TMF697 has no technician resource, TMF646 no shifts or areas). List (`X-Total-Count`) and read technicians as `{id, name, shift: [{dayOfWeek, startTime, endTime}], coverageArea: [..]}`. |
| `POST /tmf-api/workOrderManagement/v4/technician` | Creates a technician with the client's `id` (letters, digits, `.`, `_`, `-`, at most 32 characters), `name`, `shift` and `coverageArea`. 201; **409** when the id exists; 400 for invalid input. |
| `PUT /tmf-api/workOrderManagement/v4/technician/{id}` | **Replaces** name, shifts and coverage areas (a full replace, not a merge patch: no read-modify-write window). 200; 404 for an unknown id. There is no DELETE (appointments reference technicians); an empty `shift` list takes a technician out of every offer. Shift times are UTC (no time zone model): local time and DST move the working day twice a year. |
| `GET /tmf-api/workOrderManagement/v4/workOrder[/{id}]` | Read; list filters `state`, `appointment.id`, `relatedEntity.id`. |
| `PATCH /tmf-api/workOrderManagement/v4/workOrder/{id}` | Two operations, never both in one request (400). **State**: `{"state": "inProgress" \| "completed"}` (merge-patch or JSON). **This is how completion is triggered in the first slice**: the field app, or an operator, completes the job. Completing it also completes the appointment and publishes `evt.workorder.completed`. A work order must be `inProgress` before it completes (409 otherwise).<br>**Assign or reassign the technician**: `{"relatedParty":[{"id":"TECH-002","role":"technician"}]}` moves the work order **and its appointment** to that technician, slot unchanged (200 with the work order). The technician must exist (400 otherwise), be on shift in the appointment's slot and cover the place the appointment was booked for (a place-less appointment: only a `*` technician), checked on the locked technician row: **409** when not, or when a booking or reschedule took that technician's slot first. Only an `acknowledged` work order is reassigned: `inProgress`, `completed` and `cancelled` are **409**. Giving it to its current technician is a 200 that changes and publishes nothing (in any state). Ambiguous input is refused, never resolved: a `relatedParty` with more than one entry (counted by entries, so an id-less or `null` entry cannot hide a second technician), an entry whose role is not exactly `technician` (a customer, a differently cased role, a missing one, `null`: rejected rather than ignored), a technician entry without an id, or one sent together with `state`, is a 400, as is an empty patch (no `state`, an empty or `null` `relatedParty`); exactly one technician entry with an id is a 200. Records `evt.workorder.assigned` and `evt.appointment.reassigned` (section 4). |

Ids in the path (`/appointment/{id}`, `/workOrder/{id}`) must be in the **canonical UUID form**
(lower-case, 36 characters with hyphens, the form the service returns). Any other spelling of a
UUID (32 hex digits, `{...}`, `urn:uuid:...`, upper case) and any non-UUID answers 404, and the
list filter `appointment.id` answers 400, without reaching the database.

**How a status reaches the service.** The field workforce system (or, with the stand-in, an
operator) reports a visit by sending two PATCHes with `Content-Type: application/merge-patch+json`
to the work order whose id is the appointment's `relatedEntity` of role `workOrder` (or
`GET /workOrder?appointment.id=`): `{"state":"inProgress"}` and `{"state":"completed"}`. This is
the inbound status update of the WFM contract. Each is a **409 before the slot starts**: a visit
cannot begin or end before the time it was booked for. A smoke or test run reaches the slot start
with the stand-in's clock offset (`APPOINTMENT_STANDIN_CLOCK_OFFSET`, section 5), never by an
exception in the rule.

`shift` entries are weekly recurring windows: `dayOfWeek` `monday` to `sunday` (any case), `startTime` and
`endTime` as `HH:MM` in UTC (`24:00` allowed as an end); overlapping or touching windows of a day are
merged. `coverageArea` entries are a city, a postcode or `*`, compared lower-case without white space. **Shift times are UTC**: a "08:00" shift is 08:00 UTC whatever the technician's local time, so local time and daylight saving time move the working day by an hour twice a year; an operator must edit the shifts when the clocks change (the calendar is UTC too).
**Authentication and authorisation (`gap-025-appointment-api-auth`).** The API follows `docs/architecture/API_AUTH.md`:
every route, an unknown path included, needs a bearer JWT of the platform's issuer (`apiauth.Middleware` mounted on each
route: no token, an invalid, expired or wrong-audience one is a `401`, the same for every reason), and the probes
(`/healthz`, `/readyz`, `/health`) stay open. `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` are required: the service does not start
without them, and refuses a plain-`http` issuer with `APP_ENV=production` or in Kubernetes. A missing scope is a `403`
(`WWW-Authenticate: ... error="insufficient_scope"`), checked before the request is otherwise looked at.

| Operation | Scope (customer, own appointments) | Scope (every record) |
| --- | --- | --- |
| `searchTimeSlot` (POST), read and list appointments | `appointment:read` | `appointment:read:any` |
| cancel or reschedule an appointment (PATCH) | `appointment:update` | `appointment:update:any` |
| book an appointment (POST) | none: a customer never books directly | `appointment:create:any` |
| read, list and PATCH a work order | none | `workorder:read:any`, `workorder:update:any` |
| technician admin API | none | `technician:manage:any` |

* **Customers see only their own appointments.** A plain scope needs the customer claim of the token
  (`https://tmf.rohekood.com/customer_id`) and reaches the appointments whose `relatedParty` of role `customer` is that
  customer. Another customer's appointment, one without a customer and an unknown id answer the same `404` (no
  existence leak). The list implies `relatedParty.id` for a customer (the repository filters on `customer_id`); naming
  another customer is `403`, an empty value is `400` for everyone (never "everyone's"). A customer that reschedules cannot
  choose the technician (`403`: it needs `appointment:update:any`), it gets the first free one.
* **Only an operator or the field role can PATCH a work order**: the one scope `workorder:update:any`, held by those two roles
  and nobody else (a customer token never has it, whatever else it holds). Reading work orders is `workorder:read:any` for the
  same reason: a work order is the technician's job, not the customer's view. The role model that grants the scopes is
  `gap-010-jwt-roles-scopes-authorization`; until it lands an Auth0 administrator grants them by hand.
* **Booking is a calling service's.** The service cannot check that an order named in `relatedEntity` is the caller's (the
  BFF does that against Order Management), and the completion of an appointment's work order is recorded as that order's
  installation, so a customer token that could book against any order id could install somebody else's order.
* **The audit user is the token's subject** (a customer's `sub`, a service's client id), never `X-User-ID`, which the service
  ignores. `X-Correlation-ID` is still carried into the audit trigger and the events. The request log no longer carries a user.
* The BFF (the only caller) needs a client-credentials token with `appointment:create:any`, `appointment:read:any` and `appointment:update:any` (customer cancel and reschedule): its
  adoption is `gap-025-appointment-bff-client-credentials`, until which the BFF's appointment routes answer an upstream 401.
  The appointment service must stay reachable only from inside the cluster or compose network, as before.

Errors use the TMF error envelope `{code, reason, message, status}`; an unexpected error is a 500
whose cause is logged, never sent. `X-Correlation-ID` is carried into the audit
trigger and the events (`handler.Middleware`).

## 3. Persistence (`internal/adapter/repository`)
PostgreSQL (`tmf_appointment_db`), migrations embedded in the binary (`migrations/`), GORM,
audited tables (`audit_trigger`, acting user set per transaction by `TransactionManager.Run`,
`docs/architecture/POSTGRES_STANDARDS.md`): `technicians`, `technician_shifts`, `technician_areas`, `appointments`, `work_orders`, and the
un-audited `outbox_events`.

**Double booking is prevented by the database.** `appointments` has the partial unique index
`appointments_technician_slot_live_key` on `(technician_id, slot_start) WHERE status <> 'cancelled'`
(migration `000004`; it replaced the plain `UNIQUE` of `000001`, see the cancel model in section 6). Booking never reads "is it free" and then writes: it inserts,
and the unique violation of the loser of a race becomes `domain.ErrSlotUnavailable` (409), whatever
the number of replicas or concurrent requests. Without a requested technician the use case tries
the technicians in id order, each attempt in its own transaction (a failed insert aborts a
transaction), and refuses with 409 only when every technician is taken. Tests:
`TestCreateAppointment_ConcurrentBookingsOfOneSlotAdmitExactlyOne` (12 racers, one technician: one
winner) and `TestConcurrentBookings_NeverDoubleBookATechnician` (8 racers, two technicians: exactly
two bookings, one per technician).

**Cancel and reschedule use the same guard.** `MoveAppointment` is an `UPDATE` of technician and
slot: a move into a slot a booking (or another move) took first fails with the same unique
violation, `domain.ErrSlotUnavailable` (409), and without a requested technician the use case tries
the current technician, then the others in id order, each attempt in its own transaction. Cancel,
reschedule and completion all lock the **work order** row first (`LockWorkOrderByAppointment` /
`LockWorkOrder`, `SELECT ... FOR UPDATE`) and only then touch the appointment, so they serialise per
appointment and cannot deadlock. Tests: `TestConcurrentRescheduleAndBooking_OfOneSlotAdmitExactlyOne`
(a reschedule and a booking racing for one technician's slot: one wins, the other is 409, repeated
5 times), `TestMoveAppointment_RacingABookingForTheSameSlotAdmitsExactlyOne` (the same at repository
level), `TestConcurrentCancelAndCompletion_ExactlyOneWins`.

**Concurrent reschedules to different slots are last-writer-wins.** Two reschedules of one
appointment to different free slots both succeed: the second waits on the work order lock, then
moves the appointment from where the first left it, so the final state is the later move and the
two `evt.appointment.rescheduled` events chain (`previous` of the second is the new slot of the
first). This is by design: the TMF646 PATCH carries no version or `If-Match` precondition, so the
service cannot tell the second caller that the appointment changed under it. The races are tested
deterministically (`TestConcurrentReschedules_ToDifferentSlotsApplySeriallyAndAgree`,
`TestConcurrentReschedules_ToTheSameSlotApplyOnce`,
`TestConcurrentRescheduleAndCancel_OfOneAppointmentEndConsistent`): `usecase.WithAfterLockHook`, nil
in production, holds the first transaction open right after it locked the work order, and the test
asserts the second cannot get past the lock meanwhile (it waits until `pg_locks` shows the second backend queued on a row lock, with no fixed sleep and a timeout that fails), so replacing the lock with a plain read fails
every run. A cancelled or completed appointment is refused up front, before any transaction.

**Reassignment uses the same guard and lock order.** `AssignTechnician` locks the work order
(`LockWorkOrder`, `FOR UPDATE`), then the target technician `FOR SHARE` (`LockTechnicianShared`) and
re-checks `CanTake` on the locked row with the appointment's stored place, then moves the appointment
row with `MoveAppointment` (same slot, new technician): the partial unique index decides a race with
a booking or a reschedule into that technician's slot (`ErrSlotUnavailable`, 409, nothing written or
published). It serialises with cancel, reschedule, start and completion on the work order lock, so
it cannot deadlock with them. Tests: `TestAssignVersusBook_TheBookingFirstWinsTheSlot` and
`TestAssignVersusBook_TheReassignmentFirstWinsTheSlot` (the two outcomes of the race, each held
deterministically with `usecase.WithAfterLockHook` on the reassigning use case or
`usecase.WithBeforeTechnicianLockHook` on the booking one), `TestAssignVersusBook_FreeRunningNeverDoubleBooks`,
`TestAssignVersusCancel_SerialiseOnTheWorkOrderLock`, `TestAssignVersusCompletion_SerialiseOnTheWorkOrderLock`,
`TestAssignVersusStart_SerialiseOnTheWorkOrderLock` (as are the reschedule race tests above: the second caller is shown queued behind the lock
by `pg_stat_activity` reporting a lock wait, not by sleeping) and `TestAssign_AShiftEditedBeforeTheLockIsSeen`.

Completion locks the work order row (`SELECT ... FOR UPDATE` on the transaction), so concurrent
completions serialise and exactly one records the event
(`TestConcurrentCompletions_RecordOneEvent`).

## 4. Events (transactional outbox)
Written to `outbox_events` in the transaction of the change, relayed to the topic exchange
**`ex.domain.workforce`** (declared in `scripts/rabbitmq/definitions.json`) by the same relay as
`service-catalog` (`FOR UPDATE SKIP LOCKED`, retry with backoff, `DEAD` after 8 attempts, at-least-once,
only `X-User-ID` and `X-Correlation-ID` re-attached). Published rows older than
`APPOINTMENT_OUTBOX_RETENTION` (default 168h) are pruned (`pkg/outbox`).

| Routing key | When | Body |
| --- | --- | --- |
| `evt.appointment.booked` | a booking commits | `{appointment: {id, status, technicianId, startDateTime, endDateTime, customerId, productOrderId, placeId, workOrderId}}` |
| `evt.workorder.created` | the same transaction | `{workOrder: {id, state, type, appointmentId, technicianId, scheduledStartDateTime, scheduledEndDateTime, productOrderId}}` |
| `evt.workorder.completed` | the work order becomes `completed` (once) | the same body with `state: completed` and `completionDate` |
| `evt.appointment.cancelled` | a cancel commits (not a repeat of one) | the booked body with `status: cancelled` |
| `evt.workorder.cancelled` | the same transaction | the work order body with `state: cancelled` |
| `evt.appointment.cancelled`, `evt.workorder.cancelled` **of a visit a customer erase cancels** | the erase's phase 1 (`Scheduling.CancelForErasure`, s.9), same transaction as the cancel | **pseudonymised** (free of this service's customer data): `{appointment: {id, status: cancelled, technicianId, startDateTime, endDateTime, workOrderId}, anonymised: true}` and `{workOrder: {id, state: cancelled, type, appointmentId, technicianId, scheduledStartDateTime, scheduledEndDateTime}, anonymised: true}`: no `customerId`, `productOrderId` or `placeId`, the fields are listed one by one in `publisher/events.go`. Same routing keys as the ordinary events, so a subscriber sees the state change either way (TMF646 notifies every appointment state change, TMF697 every work order one); `anonymised: true` is an additive marker (the field name is historical: the data is pseudonymous, not anonymous), and the erase's outbox scrub leaves the rows that carry it. These are this service's own events (the routing keys and bodies are an internal contract, not a TMF payload; TMF646 and TMF697 define only the state change notifications a hub subscriber expects). **Pseudonymised, not anonymous (PERSONAL_DATA.md 4.6):** the ids remain, and a subscriber that kept the earlier `evt.appointment.booked` (it carries `customerId`) can join the appointment or work order id back to the customer. The cancel event does not itself tell a subscriber who the customer is, so subscribers must erase their copies on `evt.customer.deleted`. `technicianId` is the retained booking data; the technician's name is staff data and is not in the event. |
| `evt.appointment.rescheduled` | a reschedule commits (not a move to the slot it already holds) | the booked body as it is now (new technician and slot) plus `previous: {technicianId, startDateTime, endDateTime}` |
| `evt.workorder.rescheduled` | the same transaction | the work order body with the new technician and schedule |
| `evt.workorder.assigned` | a reassignment commits (not a repeat of the current technician) | the work order body as it is now (new technician, same schedule) plus `previous: {technicianId}` |
| `evt.appointment.reassigned` | the same transaction | the booked body as it is now (new technician, same slot) plus `previous: {technicianId, startDateTime, endDateTime}` (the shape of the rescheduled event) |

Only `q.workforce.completed` (dead-letter chain `q.workforce.completed.dlx` / `.dlq`) is bound,
to `evt.workorder.completed`: its consumer is Order Management (`gap-025-appointment-order-integration`, which records the
installation on the product order, `services/order-management/docs/ARCHITECTURE.md` s.1.6). The queue and binding are unchanged. Before
that consumer ran the broker kept the events there (a publish with no bound queue is dropped without error, which is
why the completion event has one). The booked, created, cancelled, rescheduled, assigned and reassigned events of this service have no consumer yet and no queue (nothing to
add to `definitions.json` or `recordedSeams`: the new keys use the existing exchange, and a consumer
such as the order integration binds its own queue when it arrives).

## 5. Operations
Configuration (environment): `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required; `CUSTOMER_ID_CLAIM_KEY` optional, section 2), `HTTP_PORT` (default 8080),
`APPOINTMENT_OUTBOX_RETENTION`, `APPOINTMENT_WFM_TIMEOUT` (default `5s`, a positive Go duration: the
deadline of each `Dispatch` and `CancelDispatch` made inside a transaction, see section 8), and the `DB_*` pool settings of `pkg/dbpool`. The workforce
adapter is chosen by `APPOINTMENT_WFM_PROVIDER` (default and only value `standin`); with
`APP_ENV=production` (or `prod`) the stand-in is **refused at start, before the database or the
broker is opened**, unless `APPOINTMENT_WFM_ALLOW_STANDIN=true` (a warning is logged then)
(`cmd/server/workforce.go`). Stand-in only: `APPOINTMENT_STANDIN_SEED_CREW=true` loads the fixture
crew (`TECH-001`, `TECH-002`, Monday to Friday 08:00-16:00 UTC, area `*`) when the crew table is
empty (compose sets it true; an existing crew is never touched), and
`APPOINTMENT_STANDIN_CLOCK_OFFSET` (a duration such as `240h`) moves the service's clock forward;
the offset **and the seed** are refused in production even with the override (fixture technicians
must not take real visits). Probes on the same
port: `/healthz` (liveness), `/readyz` and `/health` (readiness: database ping). Compose: service
`appointment`, port `${APPOINTMENT_PORT:-8092}`. Logs are JSON; a request logs method, path
(ids only, never the query string), status and correlation id, never a body or a token.

## 6. Decisions of the first slice
* **One service for TMF646 and TMF697**, see the overview. Splitting later means moving the
  `work_orders` table and the completion path behind an event.
* **Slots are a calendar rule, not data.** No skills, travel time or holidays; the unit of booking
  is the slot start, so the database constraint is a unique key on (technician, slot start).
  Per-technician shifts and coverage areas narrow the grid, see "Technician availability" below.
* **Completion trigger: a REST call** (`PATCH` of the work order state), not an event from a field
  system, which does not exist yet. The event it publishes is the contract a real field system or
  the fulfilment step will use.
* **Completion rule (`gap-025-appointment-and-workforce-followups`, `real-wfm-port`).** A work order
  completes only from `inProgress`, and neither step happens before the slot starts. Rejected:
  completing straight from `acknowledged` (a job nobody started would be "done", and the two
  states would mean nothing). The not-before-slot-start rule was first left out (slots lie up to 14
  days ahead and there was no technician app, so completion could not be driven); it is restored
  now that the WFM reports real visits, which are never early. Tests and smoke runs reach the slot
  start by moving the clock (`usecase.WithClock`; `APPOINTMENT_STANDIN_CLOCK_OFFSET` in compose),
  not by weakening the rule. Behaviour change: `PATCH {"state":"inProgress"|"completed"}` before
  the slot starts, which used to be 200, is now 409. An order already `inProgress` with a future
  slot (started before the rule existed, or after a clock regression) cannot complete either until
  its slot starts after the upgrade; this is tested at use-case level.
* **Path ids must be canonical UUIDs.** `uuid.Parse` also accepts 32-hex, braced and `urn:uuid:`
  forms and upper case; the handler now requires `uuid.String() == id`, so those answer 404 (400 for
  the `appointment.id` filter). Consistent with the BFF (`me_order_handlers.go`, which forwards only
  the canonical form) and harmless to clients, since the service only ever returns canonical ids.
  The other services follow the same rule where their ids are UUIDs (agreement, since
  `malformed-id-handling-alignment`); service-catalog and geo-address ids are not UUIDs (see their docs).
* **TMF646/TMF697 conformance gaps, decided out of scope for the demo** (none is needed by a
  consumer in this repository; each can be added without breaking the current API):
  * *Event hub and listeners* (`/hub`, `/listener`): events go through the RabbitMQ outbox
    (section 4), the platform's one notification channel; HTTP callbacks would need a subscriber
    store and delivery retries for no consumer.
  * *`fields=` attribute selection*: the resources are small; clients ignore what they do not need.
  * *`POST` and `DELETE` of `workOrder`*: a work order exists only because a booking created it,
    in the same transaction as the appointment and its events; a free-standing one would have no
    appointment or slot.
  * *`DELETE` of `appointment`*: it would erase the history cancel keeps (status `cancelled`); cancel is
    `PATCH {"status":"cancelled"}`.
  * *Thin `workOrder`* (only category, state, dates, relatedParty; no `priority`, `externalId`,
    `note`): nothing writes or reads them; adding unused columns would be untested surface. Add them
    with the first consumer that needs them (the order integration, `gap-025-appointment-order-integration`).
* **Cancel model (`gap-025-appointment-followups`): a status, not a delete, and a partial unique
  index.** A cancelled appointment and work order stay as history (`status`/`state` `cancelled`,
  listable with `?status=cancelled`) and an audit trail; the booking guard becomes
  `UNIQUE (technician_id, slot_start) WHERE status <> 'cancelled'`, so the slot is free the moment the
  row is cancelled and the database still decides every race. Rejected: deleting the rows (loses the
  history the orders and events refer to), and keeping the plain unique key with a "released" flag
  cleared on a re-book (a second writer touching the cancelled row, and a window where the slot is
  both free and held). Completed appointments keep holding their slot (the visit happened). The cost
  is one migration (`000004`) and that slot search and `BookedSlots` must filter cancelled rows.
  **The `000004` down migration is lossy:** the older schema has no `cancelled` status, so rolling
  back deletes every cancelled appointment and work order (their history, and the rows the
  `evt.*.cancelled` events refer to) before restoring the plain unique key and the old checks. Take a
  backup before rolling back past `000004`; the roll-forward is not affected.
* **Cancel and reschedule rules.** Cancel: allowed while the work order is `acknowledged` or
  `inProgress` (a visit may be called off after it started), refused (409) once `completed`; repeating
  it is a no-op. Reschedule: keeps the appointment id, the work order id and the opaque references,
  moves technician and slot on both rows; allowed only while the work order is `acknowledged` (a
  started job is not moved); the target must be an offered slot; a move to the slot it already holds
  is a no-op with no event. A reschedule is not a cancel plus a booking: the
  ids are stable, so consumers of `evt.appointment.rescheduled` update their view of the same appointment. Cancel and reschedule
  are `PATCH`es of the appointment (TMF646), not endpoints on the work order, which stays
  read/start/complete only (`PATCH workOrder {state: cancelled}` is a 400).
* **Technician availability (`gap-025-appointment-technician-availability`).**
  * *Shift model: weekly recurring windows (UTC), not dated shifts.* Table `technician_shifts`
    (technician, weekday, start and end minute). Rejected: dated shifts (a row per technician and
    day: the 14-day horizon would need a generator or constant upkeep, and the demo has no roster
    to import), and holiday or leave calendars (nothing asks for them; a dated exception table can
    be added beside the weekly windows later). Time zones: UTC like the calendar, so a "08:00" shift
    is 08:00 UTC. A slot is within a shift when it starts at or after the window start and ends at or
    before its end, on the weekday of its start; adjacent windows are merged on write so a slot may
    span them.
  * *Area model: a coverage area is a city or a postcode (or `*`), matched against the `city` and
    `postcode` the request names.* Table `technician_areas`. **`placeId` is not resolved.** Address
    ids from `geo-address` are sealed opaque tokens that only that service opens; decrypting one here
    would couple this service to its key and put the street address into it, so the id stays an
    opaque reference. The caller (the order integration, `gap-025-appointment-order-integration`)
    already has the address and sends `relatedPlace.city`/`postcode` next to the id; that is the
    "city or postcode from the request" first slice. Rejected: a place-to-area lookup table (needs
    the same data source, which does not exist), geo polygons or distance (no coordinates in the
    request). A request that names no city or postcode is not a way around coverage: only technicians whose
    areas include `*` match it (an area-only technician is never offered or booked without a place),
    which keeps callers working against the seeded `*` crew; a named place must be covered by its
    city, postcode or `*`. The appointment stores the
    city and postcode it was booked for (coarse, no street, never logged) so a reschedule picks
    from the same area.
  * *Search and booking.* `SearchTimeSlots` counts, per calendar slot, the technicians who can take it
    (`Technician.CanTake`: on shift and covering the place) and are not booked. `Book` and
    `Reschedule` try only those technicians, in id order (the current one first on a reschedule). A
    slot no technician could take is a 400 (not offered); a requested technician who cannot take it is
    a 409. **The booking unique index is unchanged and still decides every race**: availability is a
    read before the write, the same as "is the slot on the calendar" always was, and only narrows the
    candidates. **A shift or area edit between the read and the insert is guarded**: inside the booking
    transaction `Book` and `Reschedule` lock the technician row `FOR SHARE` (`LockTechnicianShared`)
    and re-check `CanTake` on the locked row; failure is `ErrSlotUnavailable` (409, or the next
    candidate when no technician was requested). `UpdateTechnician` locks the same row `FOR UPDATE`
    (deliberately, not `FOR NO KEY UPDATE`: the stronger mode conflicts with the key share lock of a
    foreign key check, so any appointment insert also queues behind an open edit), so
    an edit either committed before the lock (the booking sees it) or waits for the booking to commit.
    *Lock order:* work order (`FOR UPDATE`, reschedule only), then technician (`FOR SHARE`), then the
    appointment rows. `UpdateTechnician` takes only the technician row (and its shift and area rows)
    and never a work order or appointment lock, so no cycle exists and it cannot deadlock with a
    booking; bookings share the technician lock and do not queue behind each other. Existing
    appointments keep their technician when shifts change. Tests (`usecase.WithBeforeTechnicianLockHook`,
    nil in production, edits the shifts after the read and before the lock):
    `TestBook_AShiftEditedBeforeTheInsertIsSeen`,
    `TestBook_AShiftEditedBeforeTheInsertMovesToTheNextTechnician`,
    `TestReschedule_AShiftEditedBeforeTheMoveIsSeen`, and `TestBook_WaitsForAnOpenShiftEditAndSeesIt`
    (an open edit holds the booking back). `TestConcurrentBookings_InAnAreaOneTechnicianCoversAdmitExactlyOne` (8 racers, one
    covering technician: one winner) and the existing reschedule/booking race tests are kept.
  * *Admin API.* `/technician` under the TMF697 root (section 2): documented extension, replace
    semantics (`PUT`), writes in one transaction with the technician row locked first
    (`UpdateTechnician`, `FOR UPDATE`) so concurrent replacements serialise instead of colliding on
    the keys of the rows they delete and insert (`TestTechnicians_ConcurrentReplacementsSerialiseOnTheTechnicianRow`).
    No events: nothing consumes availability changes. Operator scope `technician:manage:any` only, see section 2.
  * *Migration `000005`* creates the shift and area tables and backfills Monday to Friday
    08:00-16:00 and `*` for any technician that already exists (a database upgraded from `000004`);
    on a new database there is none and it inserts nothing. Its down migration drops the shift and
    area tables and the place columns (lossy).
* **Work order assign and reassign (`gap-025-appointment-workorder-assign`).**
  * *API: a PATCH of the work order's `relatedParty` of role `technician` (TMF697), not a custom
    operation.* The technician is already shown there, so the TMF representation is also the way to
    change it. Rejected: a custom `POST .../assign` (non-TMF surface for no gain) and a PATCH of the
    appointment (TMF646 owns the slot, TMF697 the job and who does it; a PATCH of an appointment with
    only a `relatedParty` stays a 400). `state` and `relatedParty` in one request is a 400.
  * *Who may be assigned:* the same rule as a reschedule, on the appointment's current slot: on shift
    and covering the stored place (`Technician.CanTake`, re-checked on the `FOR SHARE`-locked row; a
    place-less appointment only takes `*` technicians). The check is not made twice: the request only
    verifies the technician exists (400), the locked check is the authoritative one (409).
  * *Which work orders:* only `acknowledged`, like a reschedule. `inProgress` is refused (the
    visit has started; whoever is there is doing it), `completed` and `cancelled` are history: 409.
    Repeating the current technician is a 200 no-op without events in any state.
  * *Events: new keys `evt.workorder.assigned` and `evt.appointment.reassigned`, not the rescheduled
    ones.* Consumers of `rescheduled` react to a slot that moved (a customer notification, a calendar
    entry); a reassignment moves nobody's time, so reusing the key would send them false alarms.
    Cost: two more keys on the existing exchange, no queue or definitions change. The bodies reuse
    the existing shapes plus `previous.technicianId`.
  * *Lock order unchanged:* work order, technician (`FOR SHARE`), appointment rows. Reassignment
    adds no lock `UpdateTechnician` could be waiting on while holding a work order or appointment
    lock, so there is still no cycle.
  * *Authentication:* only `workorder:update:any` (operator, field role) reassigns a visit, section 2.
* **Not wired into the ordering flow or the demo UI.** Offering a slot during checkout needs a
  BFF endpoint, a checkout step and UI, and a consumer that turns `evt.order.management.completed`
  into a booking; that is `gap-025-appointment-order-integration`, deliberately not half-wired
  here.
* **No chart yet** (`gap-025-appointment-chart`): the chart must carry `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`, since the service does
  not start without them.

## 7. Order integration (`gap-025-appointment-order-integration`)
* **Decision: the slot is booked after the product order exists, by the customer, not held at checkout.** The BFF books on the order
  confirmation page (`POST /api/me/orders/{id}/appointment`), tied to the product order id and the caller's customer id. Rejected:
  a hold before payment (this service has no hold concept, the order id does not exist yet, and every abandoned or declined checkout
  would lock a technician slot until a timeout and need a compensation step in the saga), and booking automatically from
  `evt.order.management.completed` (the customer would not choose the time, and a taken slot has nobody to ask). Cost: the slot can be taken
  between the search and the booking, the BFF answers 409 and the UI shows the free slots again.
* **Optional, for every order** (no offering is marked as needing an installation; the catalog holds no such rule): the order is complete
  without a visit. A held, cancelled or rejected order is offered no slot; one live appointment per order, decided by the database: migration
  000006 adds the partial unique index `appointments_order_live_key` on `order_id` over the appointments that are not cancelled (an empty
  `order_id` is not limited). The loser of two simultaneous bookings gets `domain.ErrOrderAlreadyBooked`: `409` with code `orderAlreadyBooked`
  (the BFF still checks first, for a friendly answer). A slot search for an order with a live appointment uses the place that appointment was booked for, whatever the customer typed: the BFF resolves it, so a retyped area cannot offer slots that `Reschedule` refuses. A booking never retries another technician after it. The migration fails on a database
  that already holds two live appointments of one order; an operator cancels the extra one first (no safe automatic choice); the precheck query is in `docs/RELEASING.md` ("Database prechecks before a rollout").
* **Release on order cancel (`gap-025-appointment-order-integration-followups`).** The service consumes `evt.order.management.cancelled` from its
  own queue `q.appointment.order.cancel` (bound to `ex.domain.order`, dead-letter chain `.dlx`/`.dlq`, `scripts/rabbitmq/definitions.json`;
  topology test `cmd/server/topology_test.go`): result `cancelled` or `already_cancelled` runs `CancelForOrder`, which cancels every confirmed
  appointment of the order exactly as `PATCH {status: cancelled}` does (work order, dispatch withdrawal, both events, slot free at once). Idempotent
  (a redelivery finds nothing confirmed); a completed appointment stays; not JSON, or no order id, is dead-lettered; other failures are retried.
  The consumer runs under `rabbitmq.Supervise` (reconnects); readiness still reports the database only.
* **Customers reschedule and cancel their own appointment**: the BFF exposes `POST /api/me/orders/{id}/appointment/reschedule` and `.../cancel`.
  It checks the order is the caller's, finds the appointment through the order and calls `PATCH appointment/{id}` as itself, which is why its
  credential now carries `appointment:update:any` (`docs/architecture/API_AUTH.md`).
* **Not done:** letting the recorded installation gate or advance the service order (see the decision of the followups task: it needs a product
  rule for which orders require an installation).
* BFF: `/api/me/orders/{id}/appointment[/slots|/reschedule|/cancel]` (`services/self-service/docs`): ownership is checked against the order read from Order
  Management; the city and postcode the customer types go to this service only and are never logged.

## 8. Field workforce system (WFM) port (`real-wfm-port`)
The technicians, their shifts and areas, and the carrying out of the work orders belong to an
external field workforce system. The service reaches it through `ports.Workforce`
(`internal/core/ports/ports.go`), a Go interface the use case depends on; the adapter is chosen in
`cmd/server/workforce.go`. The contract an adapter author builds against is
`docs/interfaces/external/wfm.md`.
* **Outbound.** `Technicians`, `Technician` and `TechnicianForBooking` read who can take a slot
  (search, booking, reschedule and reassignment all go through them); `Dispatch` hands the work
  order over and `CancelDispatch` withdraws it. `Dispatch` runs **inside the transaction** of the
  booking, reschedule or reassignment, after the rows are written and before the events: a
  failure rolls the whole change back (503 `workforceUnavailable`), a refused slot
  (`domain.ErrSlotUnavailable`) makes a booking try the next technician. `CancelDispatch` runs in
  the cancel transaction. Rejected: dispatching after the commit (a lost dispatch is a job nobody
  sees, and compensating needs a dispatch state, a sweeper and a retry policy); the cost is that the
  transaction is open for one provider call, and the use case bounds it itself: each
  `Dispatch` and `CancelDispatch` made in a transaction runs under a deadline (`boundedWFM`,
  `internal/usecase/scheduling.go:447`; 5 s by default, `APPOINTMENT_WFM_TIMEOUT`, validated at
  start in `readWorkforceConfig`), so an adapter that forgets its own cannot hold the row locks
  without limit. A call cut off by the deadline fails the write as `ErrWorkforceUnavailable` (503)
  and the transaction rolls back; the contract's timeout (wfm.md section 5) is the adapter's
  shorter budget inside that ceiling.
* **Inbound.** A status update (visit started, completed) is `PATCH workOrder` (section 2), the
  existing `ChangeWorkOrderState`; availability is pulled with the `Technicians` reads, not pushed.
* **Stand-in adapter** (`internal/adapter/workforce/standin`): the former local technician logic.
  The roster is the service's own tables (`ports.Repository` technician methods; the booking read
  keeps the `FOR SHARE` row lock), `Dispatch` accepts a technician who exists and can take the
  slot and place and remembers the job in memory. The technician admin API (`/technician`, section
  2) writes that roster and exists only with the stand-in (`usecase.WithLocalCrew`); with a real
  adapter it answers 501, because the provider owns the data.
* **Contract test** `internal/core/ports/workforcecontract`: the stand-in passes it in
  `standin_test.go`, and `contract_test.go` proves it fails every adapter that breaks a rule.
* **Seeded crew.** Migrations `000001` and `000005` no longer seed technicians. Existing databases
  keep the rows the earlier versions inserted (nothing is deleted: a delete could cancel the crew
  of live appointments, whose rows reference them); the migrations were edited in place, which is
  safe because the migration tool tracks only the version number. A fixture crew is the stand-in's
  `APPOINTMENT_STANDIN_SEED_CREW`, or the admin API. **An operator who configures a real WFM on
  such a database must remove or rename `TECH-001` and `TECH-002`** (reassign their appointments,
  delete their shift and area rows, then the technician rows unless history still references
  them; the exact steps are in wfm.md section 10), or visits can still be booked on them; the seed itself is refused in
  production (`readWorkforceConfig`). See `docs/interfaces/external/wfm.md` section 10.

## 9. Customer erasure (`real-gdpr-erasure-appointment`)

The service consumes `evt.customer.deleted` (Customer Management, exchange `customer.events`) and erases the
customer as `docs/architecture/PERSONAL_DATA.md` section 4 says (section 3.6 lists the data).

**Queue.** The service's own durable queue `q.appointment.customer.erasure` (override: `APPOINTMENT_ERASURE_QUEUE`),
bound to `customer.events` with `evt.customer.deleted`, dead-letter chain `.dlx` / `.dlq` like the other consumers. A
body that is not `{"id": <string of 1 to 255 characters>}` is dead-lettered without retries
(`rabbitmq.Permanent`, `erasure.Handler`); a database or workforce failure is retried. The consumer runs under
`rabbitmq.Supervise` with the order consumer. The queue, its dead-letter exchange, the DLQ and the binding are in `scripts/rabbitmq/definitions.json` (as for the
other consumers: `RABBITMQ_PASSIVE_DECLARE=true` deployments need them before the service starts) and the topology test
asserts them with `AssertConsumes`. The chart (`releases/charts/appointment`) sets `ERASURE_REF_KEY` from `tmf-secrets`.
`ERASURE_REF_KEY` is required (`erasure.LoadConsumerKeys`: the service does not start without it unless `APP_ENV` is
`dev`, `development`, `test` or `local`).

**The erase** (`usecase.EraseCustomer`, as the system user `system.appointment`, never the user of the message) has two
phases, preceded by a **marker**: the customer is written to the tombstone ledger in a short transaction of its own (under the customer's lock) before anything is cancelled, so `Book` refuses a new booking (`409 customerErased`) from then on and a customer who keeps booking cannot fail the erase over and over (`ErrLiveVisitAppeared` stays as a defence). The ledger row outlives a failed erase on purpose (the customer is being deleted; the redelivery or a replay of the dead letter completes it); the confirmation is only queued by the delivery that anonymises. **Phase 1, outside the erase transaction:**

1. every **confirmed** appointment of the customer is cancelled with `Scheduling.CancelForErasure`: work order
   `cancelled`, slot freed, **`CancelDispatch` through the `Workforce` port** so the provider drops the job it holds with the customer
   id, order id and place (the port is the only WFM call; there is no erase operation on it). A visit whose work order
   is already completed cannot be cancelled and is only anonymised. `CancelForErasure` is `Cancel` with the two cancel events **pseudonymised** (s.4: the ids, technician, slot and the new
   state, no customer, order or place, written already free of them in the same transaction). The ordinary events carry
   `customerId` and the order id, and a row committed with them would be PENDING for the relay to publish before phase 2 scrubs
   it; the pseudonymised rows name no customer, so the relay publishes them and no row naming the customer exists while phase 1 runs
   (a test runs the relay after every cancel and asserts both, `internal/adapter/worker/erase_relay_test.go`). Each visit is its own transaction,
   not part of the erase transaction: a `CancelDispatch` may take up to `APPOINTMENT_WFM_TIMEOUT`
   (5 s), and with several live visits or a slow provider the sum would exceed the consumer's 30 s message timeout
   inside one transaction, rolling back the whole erase on every delivery until the DLQ. Done one by one, what is
   cancelled stays cancelled and a redelivery carries on with the rest, so the erase converges; a provider outage
   still fails the message (retried, then dead-lettered: watch the DLQ depth, a gitops alert item).
   A delivery is bounded: phase 1 always tries one cancel, and starts no further one when the deadline of the message (30 s, `messageTimeout` in `cmd/server/main.go`) leaves less than `usecase.CancelMargin` (the workforce timeout and a second: 6 s by default), returning the retryable `usecase.ErrDeliveryBudget`; the consumer retries in process (`rabbitmq.DefaultMaxRetries`, 3 retries after the first attempt), each with a fresh timeout, so no cancel is cut off and redone and every attempt makes progress. A customer has at most one live visit per order (migration `000006`), so a realistic count is a handful; the bound matters when the provider is slow. The margin is derived from `APPOINTMENT_WFM_TIMEOUT` (`EraseCustomer.WithWorkforceTimeout`, wired in `main`), and the start is refused when the timeout plus a second does not fit in the message timeout (`readWorkforceConfig`), so raising the timeout cannot leave the margin behind.
   **Runbook: a dead-lettered erase.** In the worst case (a slow provider, each attempt cancelling one visit) a customer with more than 4 live visits (1 attempt + `DefaultMaxRetries`) is dead-lettered half-erased: the customer is on the ledger (a booking is refused), the visits cancelled so far stay cancelled, nothing is anonymised and no confirmation is sent, so customer-management's overdue alert and the DLQ depth alert fire. Replay the dead letter from `q.appointment.customer.erasure.dlq` to the queue (`docs/ERASURE_RUNBOOK.md` section 3): the replay cancels the rest with a fresh budget and completes the erase (`TestEraseCustomer_ADeadLetteredEraseIsFinishedByReplayingIt`). Raising the cancels per attempt is not possible without cutting cancels off at the message timeout, so the replay is the designed path.

**Phase 2, one transaction**, after the customer's advisory lock (so a booking racing it either commits first, or sees
the ledger). Under the lock the live visits are read again: one booked since phase 1 is not anonymised with its job
still at the provider, the erase fails with `usecase.ErrLiveVisitAppeared` and the redelivery cancels it. Then:

2. the outbox rows that name the customer (`evt.appointment.*` carries `customerId`; the work order events are found
   through the appointment ids) lose their stored headers and payload (`{"redacted": true}`) and the unsent ones become
   `DEAD` (`erasure.OutboxScrubStatement`). The pseudonymised cancel events of step 1 are not among them: appointment's own `Match` field of `erasure.OutboxScrubConfig` (`outboxMatch`, `payload.anonymised`) skips them, a per-service choice that another service would have to decide and test for itself. They name
   no customer and stay to be relayed, so consumers see the cancellation of these visits (decision in
   `real-appointment-erasure-cancel-events`: TMF646 `AppointmentStateChangeEvent` and TMF697 work order state change
   notifications are sent for every state change, so a subscriber expects it; only the personal data is dropped). The
   downstream copies of the customer are erased by their own services: the kept cancel events are pseudonymous, free only of this service's data (s.4), a subscriber that kept the earlier `evt.appointment.booked` can join their appointment and work order ids back to the customer, so each subscriber must erase its own copies on `evt.customer.deleted`; the events carry `technicianId` (retained booking data), never the technician's name.
3. `appointments.customer_id`, `order_id`, `place_id`, `place_city` and `place_postcode` and `work_orders.order_id` are
   set to `''` (the columns are `NOT NULL` with `''` as "none"): the slot stays as an anonymous booking of the
   technician's time until the work order's retention ends (the retention job belongs to `real-data-retention-policy`).
   Technicians, shifts and areas are staff data and untouched.
4. `audit.logged_actions` rows of the customer are redacted in place by `audit.redact_subject` (migration `000008`,
   whitelist per table, the actor pseudonymisation on). Work order audit rows carry the order id, not the customer id, so
   `work_orders` is keyed by `order_id` and the function is called once more for each order id the customer's
   appointments held.
   The function finds the subject's audit rows through five expression indexes on `audit.logged_actions` (`original_data ->> 'customer_id'` and `'order_id'`, the same two on `new_data`, and `user_name`; migrations `000010` to `000014`, one `CREATE INDEX CONCURRENTLY` file each, the kit's `AuditRedactIndexMigrations`) instead of reading every audit row (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning, 13 to 24 ms indexed); migration `000015` re-renders it with `IndexedLookup`. Rolling back past `000015` needs nothing: the older function is correct with the indexes, only slow; a failed index build leaves an `INVALID` index to drop by hand (MIGRATIONS.md s.3). `audit_index_migrations_test.go` pins the files to the kit's rendering and the upgrade with audit rows in place.
5. the tombstone ledger `erased_customers` (migration `000007`, HMAC of the id, never the id) gets the customer, and
   `evt.privacy.customer.erased` is stored in the outbox in the same transaction; the relay publishes it to
   `privacy.events` (`OutboxWorker.exchangeFor`), counts `appointments`, `appointments_cancelled`, `work_orders`,
   `audit.logged_actions`, `outbox_events`. A second delivery changes nothing and confirms again (`nothing_found`, same as the other adopters).

**Failure windows.** (a) `CancelDispatch` succeeded but the cancel's commit failed: the visit is still confirmed with
its job withdrawn; the redelivery cancels again (idempotent by work order id, wfm.md s.3) and completes
(`TestEraseCustomer_RedeliveryConvergesAfterACommitFailureFollowingTheWorkforceCancel`). (b) A delivery fails after
some cancels: the `appointments_cancelled` count of the confirmation is read from the database (`Anonymise` counts the anonymised `evt.appointment.cancelled` rows of the customer's appointments, which only `CancelForErasure` writes), so it counts every visit the erase cancelled whichever delivery did it. That source is the outbox, which the PUBLISHED pruner empties after `APPOINTMENT_OUTBOX_RETENTION` (7 days): a dead letter replayed later than that undercounts `appointments_cancelled` in the confirmation (the erase itself is complete: the rows are anonymised either way). Decision: acceptable, documented here. The figure is a report, not an obligation; the erase is judged by its confirmation's `erased` outcome, and a replay is meant within days (the overdue alert fires at 72 hours). A durable counter would need a new table for a number no one acts on.

**Late writes.** `Scheduling.Book` checks the ledger inside its transaction (under the same customer lock) and refuses
a booking for an erased customer with `domain.ErrCustomerErased`: `409` code `customerErased`; nothing is stored or
dispatched. Cancel, reschedule and the work order operations touch anonymous rows and need no check.

**Canonical customer id** (PERSONAL_DATA.md 4.13). The id is stored, listed by and matched in the form
`erasure.CanonicalCustomerID(strings.TrimSpace(id))` (`domain.CanonicalCustomerID`): `Book`, the list filter, the
token's customer in the handler and the erase. Migration `000009` rewrites the existing rows and their audit copies and
adds a `BEFORE INSERT OR UPDATE OF customer_id` trigger so no other writer can store another form (irreversible data
change: take a backup first; the down file drops only the trigger and the functions). All three migrations set
`SET LOCAL lock_timeout = '5s'` first.

**Decisions** (rejected alternatives in the task file `task/real-gdpr-erasure-appointment.json`): live visits are
cancelled, not kept anonymous, because a re-dispatch with the place removed fails the provider's coverage check for
area-limited technicians and a job the provider cannot tie to a customer cannot be carried out; `''` rather than a
tombstone id in the customer column (the column is a link, not a legal record, and a tombstone would still be a key
for the order index); the WFM copy of a completed or already cancelled job (ids only, at most 90 days after
completion, `docs/interfaces/external/wfm.md` section 9) is the provider's retention: the port has no erase for it.
