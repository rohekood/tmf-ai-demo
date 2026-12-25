# Architecture: Appointment and Work Force Management Service

## Overview
Appointment Management (TMF646) offers and books the time slots of the field technicians, and Work
Force Management (TMF697) holds the field work order each booking creates (`docs/ANALYSIS.md`
s.2.1 and s.2.5; owner answer D to Q1 on `gap-025-order-to-cash-scope`). One service hosts both
APIs: a work order exists only because an appointment booked it, and the booking, the work order
and their events must commit together, which one database gives for free.

This is the **first slice**: search the free slots, book one without ever double-booking a
technician, get the work order the booking creates, and complete it, which publishes the
completion event. Nothing calls it yet from the ordering flow (section 6).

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
  `completed` once the work order completes) and the opaque references `customerId`, `orderId`
  (the product order) and `placeId` (the geographic address id). **The service stores and logs no
  name and no street address**, only these ids.
* **WorkOrder** (TMF697): created with the appointment, same technician and slot, `category`
  `installation`, `state` `acknowledged`; moves to `inProgress` and `completed` (`WorkOrder.Transition`).
  Repeating the current state is a no-op (so completing twice publishes one event); leaving
  `completed` is refused (409); any other target state is a 400.

## 2. REST API (`internal/adapter/handler`)
| Method and path | Meaning |
| --- | --- |
| `POST /tmf-api/appointment/v4/searchTimeSlot` | TMF646 SearchTimeSlot. Body `requestedTimeSlot[0].validFor {startDateTime, endDateTime}` (both optional: default now to the 14-day horizon; only the first requested slot is searched). Answers 201 with `availableTimeSlot[].validFor`: the slots with a free technician, in time order. Stateless: the search is not stored. |
| `POST /tmf-api/appointment/v4/appointment` | Books `validFor` (must be exactly one offered slot, 400 otherwise). Optional `relatedParty` with role `technician` (a specific one) and `customer`, `relatedEntity` with role `productOrder`, `relatedPlace.id`. 201 with the appointment (status `confirmed`, `relatedEntity` role `workOrder` pointing at the work order). **409** when the slot is no longer available. |
| `GET /tmf-api/appointment/v4/appointment[/{id}]` | Read; list filters `relatedEntity.id` (product order id) and `status`, `offset`/`limit` (default 100, max 500), `X-Total-Count`. |
| `GET /tmf-api/workOrderManagement/v4/workOrder[/{id}]` | Read; list filters `state`, `appointment.id`, `relatedEntity.id`. |
| `PATCH /tmf-api/workOrderManagement/v4/workOrder/{id}` | `{"state": "inProgress" \| "completed"}` (merge-patch or JSON). **This is how completion is triggered in the first slice**: the field app, or an operator, completes the job. Completing it also completes the appointment and publishes `evt.workorder.completed`. |

Errors use the TMF error envelope `{code, reason, message, status}`; an unexpected error is a 500
whose cause is logged, never sent. `X-User-ID` and `X-Correlation-ID` are carried into the audit
trigger and the events (`handler.Middleware`).

## 3. Persistence (`internal/adapter/repository`)
PostgreSQL (`tmf_appointment_db`), migrations embedded in the binary (`migrations/`), GORM,
audited tables (`audit_trigger`, acting user set per transaction by `TransactionManager.Run`,
`docs/architecture/POSTGRES_STANDARDS.md`): `technicians`, `appointments`, `work_orders`, and the
un-audited `outbox_events`.

**Double booking is prevented by the database.** `appointments` has
`UNIQUE (technician_id, slot_start)`. Booking never reads "is it free" and then writes: it inserts,
and the unique violation of the loser of a race becomes `domain.ErrSlotUnavailable` (409), whatever
the number of replicas or concurrent requests. Without a requested technician the use case tries
the technicians in id order, each attempt in its own transaction (a failed insert aborts a
transaction), and refuses with 409 only when every technician is taken. Tests:
`TestCreateAppointment_ConcurrentBookingsOfOneSlotAdmitExactlyOne` (12 racers, one technician: one
winner) and `TestConcurrentBookings_NeverDoubleBookATechnician` (8 racers, two technicians: exactly
two bookings, one per technician).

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

Only `q.workforce.completed` (dead-letter chain `q.workforce.completed.dlx` / `.dlq`) is bound,
to `evt.workorder.completed`: the first consumer is the order fulfilment step
(`gap-025-appointment-order-integration`), which will take over the queue. Until then the
broker keeps the events there (a publish with no bound queue is dropped without error, which is
why the completion event has one). The booked and created events have no consumer yet and no queue.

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
  key. Per-technician availability and coverage areas are a follow-up
  (`gap-025-appointment-followups`).
* **Completion trigger: a REST call** (`PATCH` of the work order state), not an event from a field
  system, which does not exist yet. The event it publishes is the contract a real field system or
  the fulfilment step will use.
* **No cancel or reschedule**, no `Appointment` PATCH: the unique key holds a slot for ever once
  booked. The status check already allows `confirmed` and `completed` only.
* **Not wired into the ordering flow or the demo UI.** Offering a slot during checkout needs a
  BFF endpoint, a checkout step and UI, and a consumer that turns `evt.order.management.completed`
  into a booking; that is `gap-025-appointment-order-integration`, deliberately not half-wired
  here.
* **No chart yet** (`gap-025-appointment-chart`), and the API is unauthenticated
  (`gap-025-appointment-api-auth`), as the other first-slice services were.
