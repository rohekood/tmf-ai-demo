# Architecture: Appointment and Work Force Management Service

## Overview
Appointment Management (TMF646) offers and books the time slots of the field technicians, and Work
Force Management (TMF697) holds the field work order each booking creates (`docs/ANALYSIS.md`
s.2.1 and s.2.5; owner answer D to Q1 on `gap-025-order-to-cash-scope`). One service hosts both
APIs: a work order exists only because an appointment booked it, and the booking, the work order
and their events must commit together, which one database gives for free.

This is the **first slice plus cancel and reschedule** (`gap-025-appointment-followups`): search the
free slots, book one without ever double-booking a technician, get the work order the booking
creates, complete it (which publishes the completion event), and cancel or reschedule the
appointment. Nothing calls it yet from the ordering flow (section 6).

Northbound interface: REST (TMF Open APIs, like `service-catalog`), unauthenticated until the
follow-up `gap-025-appointment-api-auth`. Southbound: events through the transactional outbox.

## 1. Model (`internal/core/domain`)
* **Calendar** (`Calendar`): the rule that generates the bookable slots. Slots are computed, never
  stored: every weekday (Monday to Friday), four two-hour windows from 08:00 UTC, for 14 days from
  now (`DefaultCalendar`). A slot in the past, off the grid, on a weekend or beyond the horizon is
  not bookable.
* **Technician**: `id`, `name`. Seeded by migration `000001`: `TECH-001`, `TECH-002`. A slot is
  free while at least one technician holds no appointment in it.
* **Appointment** (TMF646): a technician, one slot, a `status` (`confirmed` at booking,
  `completed` once the work order completes, `cancelled` when cancelled) and the opaque references `customerId`, `orderId`
  (the product order) and `placeId` (the geographic address id). **The service stores and logs no
  name and no street address**, only these ids.
* **WorkOrder** (TMF697): created with the appointment, same technician and slot, `category`
  `installation`, `state` `acknowledged`; moves to `inProgress`, then `completed`
  (`WorkOrder.Transition`), or `cancelled` (only by cancelling the appointment, `WorkOrder.Cancel`).
  **Completing needs `inProgress` first**: `acknowledged` to `completed` is
  refused (409). Repeating the current state is a no-op (so completing twice publishes one event);
  leaving `completed` is refused (409); any other target state is a 400.

## 2. REST API (`internal/adapter/handler`)
| Method and path | Meaning |
| --- | --- |
| `POST /tmf-api/appointment/v4/searchTimeSlot` | TMF646 SearchTimeSlot. Body `requestedTimeSlot[0].validFor {startDateTime, endDateTime}` (both optional: default now to the 14-day horizon; only the first requested slot is searched). Answers 201 with `availableTimeSlot[].validFor`: the slots with a free technician, in time order. Stateless: the search is not stored. |
| `POST /tmf-api/appointment/v4/appointment` | Books `validFor` (must be exactly one offered slot, 400 otherwise). Optional `relatedParty` with role `technician` (a specific one) and `customer`, `relatedEntity` with role `productOrder`, `relatedPlace.id`. 201 with the appointment (status `confirmed`, `relatedEntity` role `workOrder` pointing at the work order). **409** when the slot is no longer available. |
| `PATCH /tmf-api/appointment/v4/appointment/{id}` | `application/merge-patch+json` (or JSON). **Cancel**: `{"status":"cancelled"}`. **Reschedule**: `{"validFor":{startDateTime,endDateTime}}` (exactly one offered slot, optional `relatedParty` role `technician` to ask for one). 200 with the appointment. Both at once, any other status or an empty patch: 400; a slot taken meanwhile, a completed appointment, a started (inProgress) or cancelled one that is rescheduled: **409**. Repeating a cancel is a 200 that changes and publishes nothing. |
| `GET /tmf-api/appointment/v4/appointment[/{id}]` | Read; list filters `relatedEntity.id` (product order id) and `status`, `offset`/`limit` (default 100, max 500), `X-Total-Count`. |
| `GET /tmf-api/workOrderManagement/v4/workOrder[/{id}]` | Read; list filters `state`, `appointment.id`, `relatedEntity.id`. |
| `PATCH /tmf-api/workOrderManagement/v4/workOrder/{id}` | `{"state": "inProgress" \| "completed"}` (merge-patch or JSON). **This is how completion is triggered in the first slice**: the field app, or an operator, completes the job. Completing it also completes the appointment and publishes `evt.workorder.completed`. A work order must be `inProgress` before it completes (409 otherwise). |

Ids in the path (`/appointment/{id}`, `/workOrder/{id}`) must be in the **canonical UUID form**
(lower-case, 36 characters with hyphens, the form the service returns). Any other spelling of a
UUID (32 hex digits, `{...}`, `urn:uuid:...`, upper case) and any non-UUID answers 404, and the
list filter `appointment.id` answers 400, without reaching the database.

**How a demo operator completes a work order** (there is no technician app): read the work order
id from the appointment's `relatedEntity` of role `workOrder` (or `GET /workOrder?appointment.id=`),
then send two PATCHes with `Content-Type: application/merge-patch+json`:
`{"state":"inProgress"}` and `{"state":"completed"}`. Both work at any time, including before the
slot starts, so a freshly booked demo appointment can be driven to completion at once.

Errors use the TMF error envelope `{code, reason, message, status}`; an unexpected error is a 500
whose cause is logged, never sent. `X-User-ID` and `X-Correlation-ID` are carried into the audit
trigger and the events (`handler.Middleware`).

## 3. Persistence (`internal/adapter/repository`)
PostgreSQL (`tmf_appointment_db`), migrations embedded in the binary (`migrations/`), GORM,
audited tables (`audit_trigger`, acting user set per transaction by `TransactionManager.Run`,
`docs/architecture/POSTGRES_STANDARDS.md`): `technicians`, `appointments`, `work_orders`, and the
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
asserts the second cannot get past the lock meanwhile, so replacing the lock with a plain read fails
every run. A cancelled or completed appointment is refused up front, before any transaction.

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
| `evt.appointment.rescheduled` | a reschedule commits (not a move to the slot it already holds) | the booked body as it is now (new technician and slot) plus `previous: {technicianId, startDateTime, endDateTime}` |
| `evt.workorder.rescheduled` | the same transaction | the work order body with the new technician and schedule |

Only `q.workforce.completed` (dead-letter chain `q.workforce.completed.dlx` / `.dlq`) is bound,
to `evt.workorder.completed`: the first consumer is the order fulfilment step
(`gap-025-appointment-order-integration`), which will take over the queue. Until then the
broker keeps the events there (a publish with no bound queue is dropped without error, which is
why the completion event has one). The booked, created, cancelled and rescheduled events have no consumer yet and no queue (nothing to
add to `definitions.json` or `recordedSeams`: the new keys use the existing exchange, and a consumer
such as the order integration binds its own queue when it arrives).

## 5. Operations
Configuration (environment): `DB_URL` and `RABBITMQ_URL` (required), `HTTP_PORT` (default 8080),
`APPOINTMENT_OUTBOX_RETENTION`, and the `DB_*` pool settings of `pkg/dbpool`. Probes on the same
port: `/healthz` (liveness), `/readyz` and `/health` (readiness: database ping). Compose: service
`appointment`, port `${APPOINTMENT_PORT:-8092}`. Logs are JSON; a request logs method, path
(ids only, never the query string), status, correlation id and user, never a body.

## 6. Decisions of the first slice
* **One service for TMF646 and TMF697**, see the overview. Splitting later means moving the
  `work_orders` table and the completion path behind an event.
* **Slots are a calendar rule, not data.** No technician shifts, regions, skills, travel time or
  holidays; the unit of booking is the slot start, so the database constraint is a plain unique
  key. Per-technician availability and coverage areas are still a follow-up
  (`gap-025-appointment-technician-availability`, split off `gap-025-appointment-followups`, see below).
* **Completion trigger: a REST call** (`PATCH` of the work order state), not an event from a field
  system, which does not exist yet. The event it publishes is the contract a real field system or
  the fulfilment step will use.
* **Completion rule (`gap-025-appointment-and-workforce-followups`).** A work order completes only
  from `inProgress`. Rejected: completing straight from `acknowledged` (a job nobody started
  would be "done", and the two states would mean nothing), and a not-before-slot-start rule (slots
  lie up to 14 days ahead and the demo has no technician app, so completion could not be driven;
  the demo operator would have to wait or edit the clock). The cost is one extra PATCH. Behaviour
  change: `PATCH {"state":"completed"}` on an `acknowledged` work order, which used to be 200, is now 409.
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
* **Split: per-technician availability and the work order start/assign flow moved to
  `gap-025-appointment-technician-availability`.** Shifts and coverage areas need new tables
  (shifts per technician and weekday, coverage by place), a way to resolve `placeId` (an opaque geo-address
  id) to an area, a rewrite of slot search and booking to be per technician, and an admin API; the
  start/assign flow needs the same technician model. That is a second reviewable change of the same size
  as cancel and reschedule, so it is its own task (`searchTimeSlot` and `Book` keep using the fixed
  calendar until then).
* **Not wired into the ordering flow or the demo UI.** Offering a slot during checkout needs a
  BFF endpoint, a checkout step and UI, and a consumer that turns `evt.order.management.completed`
  into a booking; that is `gap-025-appointment-order-integration`, deliberately not half-wired
  here.
* **No chart yet** (`gap-025-appointment-chart`), and the API is unauthenticated
  (`gap-025-appointment-api-auth`), as the other first-slice services were.
