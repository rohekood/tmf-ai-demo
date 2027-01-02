# Architecture: Assurance Service

## Overview
Assurance is the fallout step of the order-to-cash scope (`docs/ANALYSIS.md` s.2.2 and s.6,
`docs/ANALYSIS_BROADBAND.md` Assurance: Trouble Ticket creation on failure; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). When an order cannot proceed on its own, a **TMF621 TroubleTicket** is
opened with the order's context so an operator can work it, and **resolving the ticket publishes
`evt.troubleticket.resolved`**: the signal meant to resume the process (Order Management consumes it for a held
order's ticket, `gap-025-assurance-resume-held-order`; nothing resumes a failed service order yet; see section 3).

This is the **first slice** (`gap-025-assurance-sla-and-fallout`): tickets from the two events that
mean "an order needs attention", a REST API to work them, and the resolution event; the **SLA clock**
(`gap-025-assurance-sla-clock`, section 8) adds a due date per ticket and the breach event, and the
**B2B order level clock** (`gap-025-assurance-b2b-order-sla`, section 9) a due date per B2B product order. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, the transactional outbox for publishing, RabbitMQ consumers for the events.

```
ex.domain.service  evt.service.order.state.changed -> q.assurance.service -> state failed: open a ticket (one tx with its outbox row)
                   (dead letters: q.assurance.service.dlx -> q.assurance.service.dlq)
ex.domain.order    evt.order.management.held       -> q.assurance.order   -> open a ticket
                   (dead letters: q.assurance.order.dlx -> q.assurance.order.dlq)
REST               POST/GET/PATCH troubleTicket (the same use cases)
ex.domain.order    evt.order.management.created | .fulfilment.changed | .cancelled -> q.assurance.order.sla -> B2B order clock
                   (dead letters: q.assurance.order.sla.dlx -> q.assurance.order.sla.dlq; B2B = Customer Management query.customer.get)
customer.events    evt.customer.deleted            -> q.assurance.customer.erasure -> erase the customer's tickets (section 10; off unless ASSURANCE_ERASURE_QUEUE is set)
                   (dead letters: q.assurance.customer.erasure.dlx -> q.assurance.customer.erasure.dlq)
SLA monitor        every ASSURANCE_SLA_INTERVAL: open ticket / unfulfilled B2B order past its due date -> breached (one tx with its outbox row)
outbox relay       -> ex.domain.assurance  evt.troubleticket.created | .resolved | .sla.breached | evt.order.sla.breached
                   -> privacy.events       evt.privacy.customer.erased (the erase's confirmation)
```

## 1. What opens a ticket (decision)
Events that already exist, consumed from **queues of this service's own**, one per exchange (a
consumer is bound to one exchange): `q.assurance.service` (bound to `ex.domain.service`,
`evt.service.order.state.changed`) and `q.assurance.order` (bound to `ex.domain.order`,
`evt.order.management.held`), each with its dead-letter exchange and queue in
`scripts/rabbitmq/definitions.json`. No publisher changes.

| Source | Opens | Key (one ticket per key) | Severity, type |
| --- | --- | --- | --- |
| service order enters `failed` | fulfilment fallout | `serviceOrder:<serviceOrder.id>` | major, `fulfilmentFallout` |
| order held for the credit review (resolving the ticket does not decide the review) | credit review | `order:<orderId>:held` | minor, `creditReview` |
| an operator over REST | whatever it says | none | minor and `general` by default |

* **The fallout source is the failed service order event, not Order Management's fulfilment
  record.** Order Management records the same failure on the product order (`fallout: true` in
  `evt.order.management.fulfilment.changed`, `docs/interfaces/order-management.json`), but that is a
  derived copy of `evt.service.order.state.changed`: consuming both would be two sources for one
  failure (deduplicated only because the keys happen to agree), a third queue and no new
  information, since the service order event carries the order, saga and customer ids. Rejected.
* **A held order gets a ticket although the credit review path exists.** The review itself
  (`cmd.order.management.review`, `scripts/review-held-order.sh`) stays Order Management's; the
  ticket is the operator's work item and audit trail for it. **Resolving the ticket with `resolutionCode`
  `approved` or `rejected` decides the review** (any other code is refused with a 400) (`gap-025-assurance-resume-held-order`): Order Management consumes
  `evt.troubleticket.resolved` from `q.order.management.assurance` and applies the review through its use case (section 3,
  `services/order-management/docs/ARCHITECTURE.md` s.1.3.1); any other code leaves the order held, and the operator can still
  decide through `scripts/review-held-order.sh` / `cmd.order.management.review`.
* **Idempotent on the source key** (partial unique index on `source_key`): the relay's and the
  broker's at-least-once delivery, a replay, or a later event of the same service order open nothing
  and announce nothing. The insert is `ON CONFLICT DO NOTHING`, so two replicas racing on one event
  also open one ticket (`TestCreateTicket_ConcurrentSameKeyInsertsOnce`).
* **Invalid is dead-lettered, transient is retried**, like every consumer here: not JSON, a failed
  service order without an id, a held event without an `orderId` (or over-long ids) go to the
  `.dlq`; a database failure is retried. Other service order states are acknowledged and ignored.

## 2. Model (`internal/core/domain`)
* **Ticket** (`trouble_tickets`): name, description, `severity` (minor, major, critical),
  `ticketType`, `source` (`serviceOrderFailed`, `orderHeld`, `manual`), `sourceKey`, `status`,
  the order context (`orderId` = the product order, `serviceOrderId`, `sagaId`, `customerId`: opaque
  ids, may be empty), `statusChangeReason`, `resolution`, `resolutionCode`, dates. The TMF621
  `relatedEntity` list is derived from the order ids in the response and the events.
* **Status machine:** `acknowledged` -> `inProgress` -> `resolved` -> `closed`; `resolved` may
  also be reached straight from `acknowledged`; `cancelled` from `acknowledged` or `inProgress`;
  `closed` and `cancelled` are final. **A resolved ticket is never reopened:** its resolution
  resumed the process already, and a second resolution would resume it twice. A request for the
  status a ticket is in changes and announces nothing (idempotent); a move the machine forbids is a
  409; resolving without a resolution text is a 400. Statuses of TMF621 this slice does not
  implement: `held`, `pending`, `rejected`.
* Dates are stored as the database keeps them (UTC, microseconds), so the answer, the event and the
  read back agree.

## 2b. Spec walk (docs/ANALYSIS.md s.6)
The sequence there: the process raises a ticket with the order as context, the operator resolves it,
a TicketResolved notification resumes the process, then the customer is told of the delay. Delivered:
ticket with order context, resolution, the notification (`evt.troubleticket.resolved`). Differences:
the doc's severity "High" is the TMF621 value `major` here (`critical` above it); the process
resumption and the TMF681 customer notice are consumers of the event (section 3 and
`gap-025-assurance-resume-failed-service-order`; the customer notice has no task yet and is a
natural consumer in customer-engagement, to be added with the resume consumers). The held order's
credit review consumer (Order Management) and the failed service order's retry (Service Ordering) exist; the customer notice does not.

## 3. "Resolution resumes the process" (decision: the designed target)
**Current behaviour: resolving a ticket publishes `evt.troubleticket.resolved`. Order Management
consumes it for a held order's ticket (`gap-025-assurance-resume-held-order`): `resolutionCode` `approved` or
`rejected` applies the credit review, any other code leaves the order held (the operator can still decide it
with `scripts/review-held-order.sh` / `cmd.order.management.review`). Service Ordering consumes it for a failed
service order's ticket (`gap-025-assurance-resume-failed-service-order`, from `q.service.ordering.assurance`):
`resolutionCode` exactly `retry` places a new service order with the failed one's items, once per ticket; any
other code retries nothing.** The rest of this section is the design.

**This service publishes the signal; the services that own each process consume it.** Resolving a
ticket (PATCH `status: resolved` with `resolution` and optional `resolutionCode`) writes
`evt.troubleticket.resolved` to the outbox in the same transaction as the status change, under the
ticket's row lock, so exactly one event exists per ticket however often or concurrently the
resolution is requested (`TestRacingResolutionsRecordOneEvent`, which sees the second request wait
on the lock in `pg_stat_activity`). What "resume" means depends on the source:

| Source | Resuming means | Owner | Delivered here |
| --- | --- | --- | --- |
| `serviceOrderFailed` | a **retry**: a new service order for the same product order (Service Ordering is idempotent per `externalId`, and a failed order is final, so the retry needs a new `externalId` and the items of the failed one) | Service Ordering | consumed by Service Ordering from `q.service.ordering.assurance` (`gap-025-assurance-resume-failed-service-order`): `resolutionCode` `retry` places a new service order under `externalId` `<orderId>:retry:<ticketId>` (idempotent per ticket, `orderId` carries the product order for Order Management); any other code resumes nothing (the code is free text here, so `retry` must be written exactly) |
| `orderHeld` | the **credit review decision**: `cmd.order.management.review` `approved` or `rejected`, taken from `resolutionCode` | Order Management (the review path stays there) | consumed by Order Management from `q.order.management.assurance` (`gap-025-assurance-resume-held-order`): `resolutionCode` `approved` or `rejected` applies the review once (idempotent per order; an order already reviewed or cancelled is a no-op). Any other code is refused here (see below), so it cannot leave the order held |
| `manual` | nothing | none | none |

Implementing the consumers means changing Service Ordering and Order Management, both outside this
task (service-ordering is in flight elsewhere), so the ticket side is complete and the consumers
are follow-up tasks. `resolutionCode` is a free token (at most 64 characters, for example `retry`,
`approved`, `rejected`) **except on a credit review ticket**: resolving a ticket of source `orderHeld` with any code other than
exactly `approved` or `rejected` (a typo, `Approved`, none) is a 400 `invalidBody` naming the two codes, the ticket stays as it was
and nothing is published (`gap-025-assurance-resume-held-order-followups`; `Ticket.Transition`). Decision: validate at PATCH in
Assurance rather than only warn in Order Management, because the operator is at the PATCH and can correct it at once, while the
warn log in Order Management reaches nobody and leaves the order held. Rejected: surfacing the failure on the ticket after the fact
(a second status, and the event would already have been published); validating the code in Order Management as well is kept as the
defence for tickets resolved before this check. The code is the operator's structured outcome, kept out of the free-text resolution so
a consumer never parses prose. Rejected: this service calling the other services (a runtime
dependency on each, and the resume would then be lost when one is down: the outbox event waits);
resuming on `closed` (an extra step before the process moves, with nothing gained).

## 4. REST (`docs/interfaces/assurance.json`)
`POST|GET /tmf-api/troubleTicket/v4/troubleTicket`, `GET|PATCH .../troubleTicket/{id}`. Same conventions as
Service Ordering: JSON errors `{code, reason, message, status}`, a canonical-UUID path id (any other
spelling is a 404 without a lookup), bodies capped at 1 MiB, paging `offset`/`limit` (100, at most
500) with `X-Total-Count`, `X-Correlation-ID` echoed.

### 4.1 Authentication and authorisation (`gap-025-assurance-api-auth`)
Bearer JWT through `pkg/apiauth` (`docs/architecture/API_AUTH.md`), secure by default:
* **The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`** (and refuses a
  plain-http issuer with `APP_ENV=production` or in Kubernetes). The refusal comes before the
  database is opened. `handler.NewREST` takes the `Authenticator`, so a handler cannot be built without one.
* **Every path but the three probes needs a valid token**, including an unknown path and a wrong
  method (all `401` with `WWW-Authenticate: Bearer`, so the API is not mapped by its 404s). One mux
  serves both: `GET /healthz`, `/readyz`, `/health` and `GET /metrics` (the pending order SLA gauges, section 9) are the only open entries.
* **Operators only.** Tickets are the operators' work queue and a ticket carries no ownership a
  customer could be matched on, so every scope is an `:any` scope and there is no customer variant:

| Route | Scope |
| --- | --- |
| `GET troubleTicket`, `GET troubleTicket/{id}` | `troubleticket:read:any` |
| `POST troubleTicket` | `troubleticket:create:any` |
| `PATCH troubleTicket/{id}` | `troubleticket:update:any` (resolving publishes `evt.troubleticket.resolved`) |

  A missing scope is `403` with `error="insufficient_scope"`, answered before the path id, the query
  or the body is looked at. Which Auth0 role holds the three scopes (the operator role) is
  `gap-010-jwt-roles-scopes-authorization`; until then an administrator grants them by hand, to
  named operators and never to a customer-facing credential. A customer token holds none of them.
* **The audit user is the token's subject** (`sub`, or the client id of a calling service), never
  `X-User-ID`, which is ignored (and no longer logged).
* **No internal caller today.** Nothing in the repository (BFF, pocv, order-management,
  service-ordering, the e2e tests, scripts) calls this API: tickets are opened from broker events,
  which carry no token. A future caller (a back-office UI, a resume consumer's REST fallback) needs
  its own client-credentials token with the scopes above.

## 5. Persistence and events
* `trouble_tickets` with the audit trigger (`audit.logged_actions`, user from the token's subject
  for a REST change, the database login for one made by an event consumer or the SLA monitor) and `outbox_events` (not audited), migrations embedded in the binary.
* The outbox relay (`adapter/worker`, a copy of the other services') publishes to
  `ex.domain.assurance` (topic, declared in `definitions.json`); published rows are pruned after
  `ASSURANCE_OUTBOX_RETENTION` (default 168h). The relay does not publish mandatory: no queue is
  bound to the ticket events yet, so the broker drops them until a consumer binds its queue (the
  topology test fails when one does without updating it).
* **Upstream text in ticket descriptions.** The description of a held-order ticket (the Credit Check reason codes) and of a failed-service-order ticket (the service order's failure reason) is copied verbatim from the consumed event, cut to the description length limit and not otherwise sanitised. Both are codes or system text today, not customer text; if either event can carry customer text, the field must be sanitised or dropped before it is copied, and this note updated.
* Event bodies carry ids, status and the operator's text, no customer data. The user (the token's
  subject, when a REST change made the event) and `X-Correlation-ID` are re-attached by the relay, never a credential.

## 6. Configuration and running
`DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required; section 4.1), `HTTP_PORT` (default 8080; REST under `/tmf-api/`, probes
`/healthz`, `/readyz`, `/health` and `GET /metrics` on the same port), `ASSURANCE_OUTBOX_RETENTION`, `ASSURANCE_SLA_RULES` and
`ASSURANCE_ORDER_SLA_RULES` and `ASSURANCE_SLA_INTERVAL` (sections 8 and 9), `ASSURANCE_ERASURE_QUEUE` (unset: the erasure consumer is off; section 10), the `DB_*` pool settings. The service also makes an RPC
to Customer Management (`query.customer.get` on `customer.events`, own broker connection) to classify a customer (section 9). Compose: service `assurance`, port 8097, database `tmf_assurance_db` (from
`scripts/db-init.sql`, fresh postgres volume only). Chart and gitops mirror of the topology:
`gap-025-assurance-chart` (tmf-gitops work is on hold: the items are recorded there).

## 7. Not in this slice
* The resume consumers (section 3), the chart, and the compose smoke of the whole chain.

## 8. SLA clock (TMF623) and breach event (`gap-025-assurance-sla-clock`)
* **Due date per ticket.** When a ticket is opened (an event or by hand) its due date
  (`trouble_tickets.expected_resolution_date`, TMF621 `expectedResolutionDate`) is its creation plus
  the duration of the **rule table**, keyed by severity and ticket type (`domain.SLARules`): the exact
  `severity/type` rule, else the severity's `severity/*` rule. Defaults (they cover every severity,
  so every ticket gets a clock; **they are placeholders, not owner figures**): critical 4h, major 8h,
  minor 72h, with major `fulfilmentFallout` 4h (a customer is waiting for an order) and minor
  `creditReview` 24h. `ASSURANCE_SLA_RULES` overrides them (`major/*=2h,minor/creditReview=48h`;
  an invalid entry stops the start). The due date is fixed when the ticket is opened, so changing
  the rules never moves a ticket already open. Tickets that predate the migration have no due date
  and never breach.
* **Monitor** (`adapter/worker.SLAMonitor`, `usecase.BreachOverdue`, like Service Ordering's
  fulfilment monitor, every `ASSURANCE_SLA_INTERVAL`, default 30s, at most 100 tickets per tick,
  longest overdue first). It lists the open tickets (`acknowledged`, `inProgress`) whose due date
  is before now and that are not marked, then for each locks the row `FOR UPDATE SKIP LOCKED`,
  re-checks it, stores `sla_breached_at` and writes `evt.troubleticket.sla.breached` to the outbox
  in **one transaction**. So: a ticket breaches **exactly once** (a marked ticket is not selected
  again; the event commits with the mark), a **resolved, closed or cancelled ticket never breaches**
  (a resolution that holds the row wins and the re-check then finds it no longer open; one that
  came before the monitor looked is not selected), and any number of **replicas** may run it (a
  row another replica or a status change holds is skipped and left to it). The clock is injectable
  (`usecase.WithClock`), so the tests need no sleeping.
* **A breach does not change the ticket**: no status change, `statusChangeDate` stays, only
  `slaBreachDate` (REST extension, `sla_breached_at`) appears. The audit trigger records the
  update like any other; the outbox is the unchanged `outbox_events`.
* **What a breach triggers (decision): only the event.** A customer notice belongs to
  customer-engagement (a consumer of the event, no task yet) and an escalation (raising the
  severity, which would restart the clock) is a product decision for later; this service neither
  notifies nor escalates. Nothing consumes the event yet and the relay does not publish mandatory,
  so with no queue bound the broker drops it (the topology test fails when one is bound without
  updating it; no new binding is needed to publish).
* **No TMF623 REST resource (decision).** Nothing needs to read or edit rules at runtime and a
  rule editor would be a second API with its own auth for no consumer; the rule table is
  configuration and each ticket shows its due date and breach. Rejected: a `sla` table with REST
  (revisit if operators need to change rules without a restart).
* **The B2B order level clock is section 9** (`gap-025-assurance-b2b-order-sla`).
* Migration `000004_sla_clock` adds the two columns and a partial index for the monitor's scan
  (`down` drops them).

## 9. B2B order level SLA clock (TMF623, `gap-025-assurance-b2b-order-sla`)
`docs/ANALYSIS.md` s.2.2 says SLA Management "tracks service level agreements for B2B orders", but s.6 gives no
order level SLA and the order events carry no B2B marker (no segment, contract or agreement reference). What was
decided, and what was not:

* **The B2B marker (decision): the customer's party type, asked of Customer Management.** `evt.order.management.created`
  carries the `customerId`; the service asks Customer Management (RPC `query.customer.get` on `customer.events`, own
  broker connection, 5s timeout, `adapter/customer`, the client Customer Engagement already uses) and reads the reply's
  `partyType`: `Organization` is B2B, `Individual` is B2C (case insensitive), **the rule the owner set for Customer
  Engagement's loyalty basis on 2026-12-26** (`services/customer-engagement/docs/ARCHITECTURE.md` s.4.4). No change to
  Customer Management or Order Management is needed: both already publish what is read. A customer Customer
  Management does not know, or whose `partyType` is neither value (or none), **is never guessed**: the event is
  dead-lettered (`q.assurance.order.sla.dlq`) and no clock starts, because a missing clock would silently lose a B2B SLA; a
  **failed lookup** (no answer, an error reply, an outage of any length) is **never dead-lettered**: see "Lookup outage" below. An order without
  `customerId` has no clock (logged). Rejected: a new `segment`/`contract` field on the order events (changes Order
  Management and the cart, and nothing says where it would come from); `docs/interfaces/agreement.json` (an agreement
  is created when the order completes, after the clock should have started); the market segment of Customer
  Management (consumer-facing marketing segment, not the legal party type); copying the party type into this service
  (a second copy that can go stale).
* **The SLA terms (decision): a rule table by customer, configuration, with placeholder durations.** The docs give no
  order level duration, as with the ticket clock (section 8) it is a decision, not a question: `domain.OrderSLARules`
  maps a customer id to the time a B2B order may take, `*` is the default for every customer; the default is a single
  `*=120h` (5 days, **a placeholder chosen by the implementation, not an owner figure**). `ASSURANCE_ORDER_SLA_RULES`
  overrides it (`*=96h,cust-7=48h`; an invalid entry stops the start). A per-contract duration would need the contract
  reference on the order (nothing carries one), so the table is per customer; the owner can change the figures and
  the per-customer exceptions without code. The due date is fixed when the clock starts, so a rule change never moves a
  running clock.
* **Start and end.** Start: the order is placed, `evt.order.management.created` (the time it was processed, the event
  carries none). End: the fulfilment is complete, `evt.order.management.fulfilment.changed` with `fulfilmentState`
  `completed` (Order Management records the service order's state, whose `completed` means the service works, see
  `services/service-ordering/docs/ARCHITECTURE.md`); the clock is `fulfilled`. A **cancel** ends it as `cancelled`:
  `evt.order.management.cancelled` with result `cancelled` or `already_cancelled`, or `fulfilmentState` `cancelled`. A **failed service order does not
  end it**: the order is still unfulfilled and the fallout ticket (section 1) is worked beside the clock. A held order
  (`evt.order.management.held`) has no created event (follow-up `gap-025-assurance-b2b-order-sla-followups`): **its clock starts
  when the credit review approves it**, `evt.order.management.reviewed` with `decision` `approved` and result `applied` or
  `already_applied` (its payload carries the `customerId`; a rejection or a conflict starts nothing). The due date counts from the
  approval, not from the held event: the review is the customer's credit referral, not the provider's fulfilment time (decision;
  rejected: counting from the placement, which would breach orders that waited for a review). Same code path, same
  classification and idempotency as `created`, so an order announced both ways still has one clock.
* **Lookup outage (decision): pending rows and the monitor retry, no dead letter.** When Customer Management does not answer (the RPC
  timeout is 5s) the handler does not fail: `StartOrderClock` stores the order as an `order_slas` row of status `pending` (the time it
  was placed, customer id, `attempts`, `next_attempt_at`) and acknowledges the event. The monitor tick (`usecase.PendingStarts`, same
  worker and interval as the breach monitors, 100 per tick, `FOR UPDATE SKIP LOCKED` so replicas share the work) first **claims** each
  due row in a short transaction of its own (`ClaimPendingOrder`: lock SKIP LOCKED, move `next_attempt_at` to now plus a 1 minute lease,
  `domain.OrderLookupClaimLease`, longer than the 5s RPC timeout), so of N replicas that listed the same row only the one that claimed it
  calls Customer Management (the others find it not due); it then asks outside any transaction and decides under the row lock, which
  it takes only while `next_attempt_at` is still its claim (a replica that died after claiming leaves the row to the next tick after the
  lease; one whose lease lapsed during a very slow call does not overwrite the newer claim; a claim is not an attempt, `attempts` counts
  decided failures only). The decision: B2B opens the clock (`open`, due from the **placement** time, so the outage does not
  extend the SLA), B2C ends the row (`not_b2b`), an unknown customer or party type ends it (`unclassified`, logged at error: it has no
  clock, as the dead-lettered first delivery would not either), a failed lookup doubles the delay (15s, 30s, ... capped at 10 min) and goes
  on without limit (every attempt count is capped: the 15s doubling would overflow int64 from the 30th). A pending order that is fulfilled or cancelled meanwhile is closed by that event (status `fulfilled` or `cancelled`) and
  is not retried. Rejected: retrying in the consumer for longer (head-of-line blocking of the whole queue, the retry budget is ~25s); a
  `pkg/rabbitmq` requeue-with-delay (shared code, no delay primitive, hot loop); a DLQ replay script and runbook (an operator must notice
  and act, an order that is not replayed has no SLA). Only an order whose customer is truly unknown or unclassifiable reaches
  `q.assurance.order.sla.dlq`, and then there is nothing to replay: Customer Management must be fixed first, then the order redelivered.
* **Out-of-order end events (decision): tombstone.** A `fulfilment.changed` (completed or cancelled) or `cancelled` event that finds **no
  row** for the order (B2C, or the `created` event is not processed yet because it is on another replica or waiting in its retries)
  inserts a closed row without a customer (status `fulfilled` or `cancelled`, `customer_id` empty) with `ON CONFLICT DO NOTHING` on the
  unique `order_id`. The later `created` (or `reviewed`) event finds the row, starts nothing and logs it, so an ended order never gets a
  clock and never breaches falsely. The race is settled by the unique key alone, on any number of replicas: if the clock insert commits
  first the end event's tombstone insert conflicts and the end event closes that clock under its lock; if the tombstone commits first
  the clock insert does nothing. Cost: a B2C order leaves one tombstone row at its end (rows are small and unique per order; pruning
  them after a retention is not done yet, no `created` event comes long after an end).
* **Model** (`order_slas`, migration `000005_order_sla`, `down` drops the table and its audit trigger): `order_id`
  (unique: one clock per order), `saga_id`, `customer_id`, `status` (`open`, `pending`, `fulfilled`, `cancelled`, `not_b2b`, `unclassified`), `placed_at`,
  `due_at`, `closed_at`, `breached_at`, `attempts`, `next_attempt_at` (migration `000006_order_sla_followups`), `tombstone` (`000007_order_sla_tombstone`); audit trigger like `trouble_tickets`. The clock row is created in its own
  transaction with `ON CONFLICT DO NOTHING`, so a redelivered or concurrent event starts nothing and **an ended clock is never
  reopened**. A fulfilment or cancel of an order without a row writes the tombstone above.
* **Monitor and breach (the same worker as section 8, `usecase.Monitors`).** Each tick lists open, unmarked clocks with `due_at` before
  now (longest overdue first, 100 per tick), then locks each `FOR UPDATE SKIP LOCKED`, re-checks it, stores
  `breached_at` and writes **`evt.order.sla.breached`** to the outbox in one transaction: so an order breaches **exactly once**, a
  **fulfilled or cancelled order never breaches** (a fulfilment that holds the row wins: the monitor skips it and
  later finds it closed; one that came before the monitor looked is not selected), and any number of **replicas** can run
  it. Fulfilment or cancel closes the clock under `FOR UPDATE` (it waits for the monitor's row lock, which is short). Documented
  edge: a fulfilment that arrives after the due date but before the monitor's next tick is treated as in time
  (the clock is checked at the monitor's tick, as for tickets); with the 30s tick the window is small and the alternative
  (stamping the event's own time) would trust a producer clock.
* **What a breach triggers (decision): only the event**, as for tickets: no change to the order, no notification, no
  escalation. Nothing consumes `evt.order.sla.breached` yet and the relay does not publish mandatory, so with no queue
  bound the broker drops it. A customer notice (Customer Engagement) or an operator ticket would be consumers.
* **Topology.** Own queue `q.assurance.order.sla` on `ex.domain.order` (`created`, `reviewed`, `fulfilment.changed`, `cancelled`)
  with `q.assurance.order.sla.dlx` / `.dlq` (`scripts/rabbitmq/definitions.json`; the topology test pins the bindings and the dead-letter
  chain; gitops: `raise-gitops-assurance-order-sla-items`, and the `reviewed` binding `raise-gitops-assurance-order-sla-reviewed-binding`). A separate queue so an event that cannot be classified
  never sits in front of a credit review ticket. Customer Management's `query.customer.get` binding exists already.
* **Personal data of pending rows.** A pending row holds the `customer_id` of any customer (a B2C individual too) from the placement
  until a lookup succeeds, with an uncapped retry while Customer Management is down. The id is cleared (`OrderSLA.Resolve`, and
  `Close` of a still pending row; persisted by `SaveOrderSLAClassification` / `SaveOrderSLAClose`) when the row resolves to
  `not_b2b` / `unclassified` or an end event closes it; an open B2B clock keeps its id, a tombstone never has one. The `unclassified`
  error log carries the id (logged before it is cleared). The audit trigger copies the row, so `audit.logged_actions` keeps the
  pending-time id until the redact step of the erasure follow-up.
* **Observability of pending rows (decision): gauges, scraped from `/metrics`.** The retry has no cap, so the only other signal would be
  a per-attempt warning. `GET /metrics` (open like the probes: counts and an age, no personal data; the API stays behind the token)
  serves `assurance_order_sla_pending` (rows with status `pending`, due or not) and `assurance_order_sla_pending_oldest_age_seconds`
  (the oldest `placed_at`, 0 when none), read from Postgres at each scrape (a failed read is a scrape error, never a made-up 0) on a
  registry of its own with the Go runtime collectors. The read is cached for 5 seconds (`statsTTL`, a failure too) and one query runs at a time, so a scrape storm on the open route costs one `count(*)`/`min(placed_at)` per 5s and a gauge is at most 5s stale; the age is computed from the cached oldest `placed_at` with the replica's own clock at scrape time, while the claim lease compares app-side timestamps across replicas, so clock skew only shortens or lengthens a lease and never lets two replicas decide one row (the claim is a locked compare-and-set). The route is a deliberate open exemption, listed in `docs/architecture/API_AUTH.md`. No partial index on `placed_at WHERE status = 'pending'` yet: the pending rows are few (they resolve as soon as Customer Management answers) and `order_slas_pending_idx` already narrows the scan to them; add it if the table's pending set ever grows. The chart ships the alert `AssuranceOrderSlaPending` (`prometheusRule`, off by
  default: oldest pending older than `pendingOrderAgeSeconds`, 30 minutes, for 10 minutes, severity page); with Customer Management
  down the age grows without bound, a healthy system keeps it at the first retry delay at most. Runbook: check that Customer Management
  answers `query.customer.get` on `customer.events` and the assurance log for `customer lookup failed`; the rows resolve by themselves
  once it answers. Wiring (scrape, enabling the rule): `raise-gitops-assurance-order-sla-alert`. Rejected: an error log above an
  attempts threshold only (a log nobody alerts on is the problem); a counter incremented by the monitor (a dead monitor would hide
  the backlog; the gauge is read from the table).
* **Rows kept (decision pending).** Tombstones, `not_b2b` and `unclassified` rows are not pruned yet: their retention is an owner
  decision, tracked as `real-data-retention-assurance-order-sla`. **Migration `000006` down** deletes the rows of the new statuses
  (the old constraint rejects them) and tombstones (no customer and `closed_at = placed_at`, as `NewOrderTombstone` writes them); a pending
  row closed by an end event also has no customer but was closed after its placement, so it stays (the old schema accepts its status).
  That timestamp test alone is ambiguous (a pending row closed in its placement instant, a frozen clock or `WithOrderClock`, would match),
  so **migration `000007_order_sla_tombstone`** adds `tombstone boolean` (set only by `NewOrderTombstone`; backfilled from the same
  test) and its `down`, which runs before the `000006` down, moves the close of every row that is not a tombstone but matches by one
  microsecond, so the `000006` rollback deletes tombstones only. Rejected: a distinct tombstone status (the `000006` down would have to
  know it and the status check and every status switch change); changing the released `000006` down (it cannot read a column the
  `000007` down has dropped).
  Plainly: rows written before `000007` with `customer_id = ''` and `closed_at = placed_at` in `fulfilled`/`cancelled` are backfilled as tombstones, so a historic real close in the placement instant is classified as a tombstone (the same rollback behaviour as before `000007`); new rows are exact.
* Not here: erasure of `order_slas.customer_id` (`real-gdpr-erasure-assurance-order-sla`; pending rows, the retry of an erased customer
  and the audit redaction: `real-gdpr-erasure-assurance-order-sla-pending`), a notification of the breach, a
  TMF623 REST resource (as in section 8, the rules are configuration).

## 10. GDPR erasure (`real-gdpr-erasure-assurance`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; event shapes `docs/interfaces/customer-erasure.json`.
A trouble ticket is the operators' work item (TMF621: the related party is optional, the ticket is about the order), so on
erasure it is **kept as an operational record** and only what names a person goes: the free text an operator typed
(`name`, `description`, `resolution`, `status_change_reason`, cleared to `''`) and the customer link (`customer_id`, replaced
by one fresh `erased-<uuid>` per erase). Status, dates, severity, type, source, the order, service order and saga ids and the
resolution code stay, so the SLA clock, the breach monitor and the resume events work as before.

* **Consumer.** `evt.customer.deleted` (`{"id": ...}`) on the exchange `customer.events`, on the durable queue named by
  `ASSURANCE_ERASURE_QUEUE` (`q.assurance.customer.erasure`, dead-letter exchange `q.assurance.customer.erasure.dlx`, DLQ `.dlq`,
  binding `customer.events -> q.assurance.customer.erasure : evt.customer.deleted`, all in `scripts/rabbitmq/definitions.json` and
  pinned by `cmd/server/topology_test.go`). A malformed body is dead-lettered without retries, a database failure is retried
  (`erasure.Handler`). **The consumer is off while the variable is unset** (a warning is logged at start and no ledger is
  checked): the chart, compose and gitops must set it together with `ERASURE_REF_KEY` (and `APP_ENV` outside production) and
  declare the queue, because production declares queues passively (`real-gdpr-erasure-assurance-followups`). With the
  consumer on, the service does not start without `ERASURE_REF_KEY` (`erasure.LoadConsumerKeys`).
* **One transaction** (`usecase.EraseCustomer`, as `system.assurance`, under the customer's advisory lock): the customer's
  tickets are row-locked first (an in-flight status change or breach holds its ticket's row and writes its outbox row before it
  commits, so the erase waits for it and its scrub sees that row; the breach monitor skips a locked row); the `outbox_events` rows
  whose payload names the customer (`troubleTicket.customerId`) or one of its tickets (`troubleTicket.id`, which finds the events
  that carry the free text without the customer id) lose their payload (`{"redacted": true}`) and, when still `PENDING` or `FAILED`,
  become `DEAD`, which the relay never selects; published rows younger than `ASSURANCE_OUTBOX_RETENTION` lose their payload only,
  older ones are the pruner's; the stored headers (the acting user) of those rows are removed. Then the tickets are cleared as
  above, the customer's `audit.logged_actions` rows are redacted in place (`audit.redact_subject`, migration `000009`: a redacted
  `trouble_tickets` row keeps ids, status, severity, type, source, dates and the resolution code, and drops the free text; the
  customer id becomes the tombstone), the customer goes to `erased_customers` (migration `000008`, only HMACs) and
  `evt.privacy.customer.erased` is queued in the outbox without a user (the relay publishes it to `privacy.events`). Outcome
  `erased` when anything changed, else `nothing_found`; a second delivery changes nothing and confirms again. Counts:
  `trouble_tickets`, `audit.logged_actions`, `outbox_events`.
* **Audit user (owner decision 2026-12-29).** `audit.redact_subject` is rendered with the actor pseudonymisation on: an
  `audit.user_name` equal to the customer (an exact match) becomes the tombstone id on every audit row. Tickets are opened by
  operators and events, not by the customer, so this covers a token whose subject is the customer id.
* **Late writes** (PERSONAL_DATA.md 4.5). `OpenTicket` checks the ledger under the customer's lock in the transaction that
  stores the ticket (`ports.ErasureGuard`). For an erased customer a **manual** ticket (REST `POST`) is refused with `409`
  `customerErased` (its free text would name the person again); the ticket of an **event** (a failed service order, a held order)
  is a work item of the operators that still has to be worked, so it is **stored as the erase leaves a ticket** (tombstone id,
  no free text), and its `evt.troubleticket.created` carries no customer. Without the consumer (no keys) no ledger is read.
* **Canonical id.** The customer id is canonicalised (`erasure.CanonicalCustomerID`) when a ticket is created, for the
  `customerId` filter of the listing and by the erase, so an erase by one form of a uuid finds the tickets written under
  another. Tickets stored before this change under a non-canonical form (manual tickets only; the events carry
  `uuid.NewString` ids) are not found by it.
* **Migrations 000008 and 000009.** Both set `lock_timeout = '5s'`. 000008's down file drops the ledger (`-- LOSSY`): rolling
  back past it needs a backup first (`docs/architecture/MIGRATIONS.md`, `docs/BACKUP_RESTORE.md`); 000009's down drops the
  two audit functions. The older image still works after the up (tables and functions are only added). The SQL is the kit's
  templates rendered once (`TestMigrationsAreTheKitsTemplates` fails when the template changes); the whitelist is pinned
  against the table's columns (`TestAuditWhitelistCoversTheNonPersonalColumns`).
* **Not here.** `order_slas` (section 9): the open clock's `customer_id`, the pending rows and their retry, the
  `evt.order.sla.breached` outbox payloads and the order clock's ledger check are `real-gdpr-erasure-assurance-order-sla` and
  `real-gdpr-erasure-assurance-order-sla-pending`. The audit rows of `order_slas` are already redacted by `customer_id`
  (`audit.redact_subject` matches an unlisted table by it and keeps no key), so those tasks need no audit change beyond
  listing the table. The scan of `audit.logged_actions` by `audit.redact_subject` is not indexed
  (`real-gdpr-erasure-assurance-followups`, as the other services' `audit-redact-index` tasks).
