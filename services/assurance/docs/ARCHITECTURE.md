# Architecture: Assurance Service

## Overview
Assurance is the fallout step of the order-to-cash scope (`docs/ANALYSIS.md` s.2.2 and s.6,
`docs/ANALYSIS_BROADBAND.md` Assurance: Trouble Ticket creation on failure; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). When an order cannot proceed on its own, a **TMF621 TroubleTicket** is
opened with the order's context so an operator can work it, and **resolving the ticket publishes
`evt.troubleticket.resolved`**: the signal meant to resume the process (nothing consumes it yet, so
resolving a ticket resumes nothing today; see section 3).

This is the **first slice** (`gap-025-assurance-sla-and-fallout`): tickets from the two events that
mean "an order needs attention", a REST API to work them, and the resolution event; the **SLA clock**
(`gap-025-assurance-sla-clock`, section 8) adds a due date per ticket and the breach event. The B2B
order level clock is a follow-up (section 7). Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, the transactional outbox for publishing, RabbitMQ consumers for the events.

```
ex.domain.service  evt.service.order.state.changed -> q.assurance.service -> state failed: open a ticket (one tx with its outbox row)
                   (dead letters: q.assurance.service.dlx -> q.assurance.service.dlq)
ex.domain.order    evt.order.management.held       -> q.assurance.order   -> open a ticket
                   (dead letters: q.assurance.order.dlx -> q.assurance.order.dlq)
REST               POST/GET/PATCH troubleTicket (the same use cases)
SLA monitor        every ASSURANCE_SLA_INTERVAL: open ticket past its due date -> breached (one tx with its outbox row)
outbox relay       -> ex.domain.assurance  evt.troubleticket.created | .resolved | .sla.breached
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
  ticket is the operator's work item and audit trail for it. **Resolving the ticket does not approve
  or reject the held order today**: the order stays held and the operator still decides through
  Order Management's credit review (`scripts/review-held-order.sh`,
  `cmd.order.management.review`). Only when `gap-025-assurance-resume-held-order` lands will a
  consumer read the ticket's `resolutionCode` (not the resolution itself) and issue that command
  (section 3).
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
natural consumer in customer-engagement, to be added with the resume consumers). None of these
consumers exists yet.

## 3. "Resolution resumes the process" (decision: the designed target)
**Current behaviour: resolving a ticket only publishes `evt.troubleticket.resolved`; nothing
consumes it yet, so no process is resumed.** A held order stays held (the operator still decides it
with `scripts/review-held-order.sh` / `cmd.order.management.review`) and a failed service order is
not retried. The rest of this section is the design the follow-up consumers implement, not what
runs now.

**This service publishes the signal; the services that own each process consume it.** Resolving a
ticket (PATCH `status: resolved` with `resolution` and optional `resolutionCode`) writes
`evt.troubleticket.resolved` to the outbox in the same transaction as the status change, under the
ticket's row lock, so exactly one event exists per ticket however often or concurrently the
resolution is requested (`TestRacingResolutionsRecordOneEvent`, which sees the second request wait
on the lock in `pg_stat_activity`). What "resume" means depends on the source:

| Source | Resuming means | Owner | Delivered here |
| --- | --- | --- | --- |
| `serviceOrderFailed` | a **retry**: a new service order for the same product order (Service Ordering is idempotent per `externalId`, and a failed order is final, so the retry needs a new `externalId` and the items of the failed one) | Service Ordering | event only, nothing consumes it yet: no retry happens today; planned consumer `gap-025-assurance-resume-failed-service-order` |
| `orderHeld` | the **credit review decision**: `cmd.order.management.review` `approved` or `rejected`, taken from `resolutionCode` | Order Management (the review path stays there) | event only, nothing consumes it yet: resolving does NOT approve or reject the held order, which stays held until the operator decides via the credit review; planned consumer `gap-025-assurance-resume-held-order`, after which `resolutionCode` drives the review |
| `manual` | nothing | none | none |

Implementing the consumers means changing Service Ordering and Order Management, both outside this
task (service-ordering is in flight elsewhere), so the ticket side is complete and the consumers
are follow-up tasks. `resolutionCode` is a free token (at most 64 characters, for example `retry`,
`approved`, `rejected`): the operator's structured outcome, kept out of the free-text resolution so
a consumer never parses prose. Rejected: this service calling the other services (a runtime
dependency on each, and the resume would then be lost when one is down: the outbox event waits);
resuming on `closed` (an extra step before the process moves, with nothing gained).

## 4. REST (`docs/interfaces/assurance.json`)
`POST|GET /tmf-api/troubleTicket/v4/troubleTicket`, `GET|PATCH .../troubleTicket/{id}`. Unauthenticated
like the other first-slice domain services (`gap-025-assurance-api-auth`). Same conventions as
Service Ordering: JSON errors `{code, reason, message, status}`, a canonical-UUID path id (any other
spelling is a 404 without a lookup), bodies capped at 1 MiB, paging `offset`/`limit` (100, at most
500) with `X-Total-Count`, `X-Correlation-ID` echoed, `X-User-ID` recorded by the audit trigger.

## 5. Persistence and events
* `trouble_tickets` with the audit trigger (`audit.logged_actions`, user from `X-User-ID` or the
  system user) and `outbox_events` (not audited), migrations embedded in the binary.
* The outbox relay (`adapter/worker`, a copy of the other services') publishes to
  `ex.domain.assurance` (topic, declared in `definitions.json`); published rows are pruned after
  `ASSURANCE_OUTBOX_RETENTION` (default 168h). The relay does not publish mandatory: no queue is
  bound to the ticket events yet, so the broker drops them until a consumer binds its queue (the
  topology test fails when one does without updating it).
* Event bodies carry ids, status and the operator's text, no customer data. `X-User-ID` and
  `X-Correlation-ID` are re-attached by the relay, never a credential.

## 6. Configuration and running
`DB_URL` and `RABBITMQ_URL` (required), `HTTP_PORT` (default 8080; REST under `/tmf-api/`, probes
`/healthz`, `/readyz`, `/health` on the same port), `ASSURANCE_OUTBOX_RETENTION`, `ASSURANCE_SLA_RULES` and
`ASSURANCE_SLA_INTERVAL` (section 8), the `DB_*` pool settings. Compose: service `assurance`, port 8097, database `tmf_assurance_db` (from
`scripts/db-init.sql`, fresh postgres volume only). Chart and gitops mirror of the topology:
`gap-025-assurance-chart` (tmf-gitops work is on hold: the items are recorded there).

## 7. Not in this slice
* **The B2B order level SLA clock** (`docs/ANALYSIS.md` s.2.2 lists SLA Management as "tracks service
  level agreements for B2B orders"): `gap-025-assurance-b2b-order-sla`. See section 8.
* The resume consumers (section 3), the chart, API auth, and the compose smoke of the whole chain.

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
* **B2B order level clock: not delivered, follow-up `gap-025-assurance-b2b-order-sla`.**
  `docs/ANALYSIS.md` s.6 (and s.2.2) give no order level SLA: no duration, no definition of a B2B
  order and nothing in the events this service consumes (`evt.service.order.state.changed`,
  `evt.order.management.held`) says whether an order is B2B (no customer segment or contract
  reference). An order clock would need that data from Order Management or the customer, and the
  order's start and end (fulfilment complete), so it is recorded rather than guessed.
* Migration `000004_sla_clock` adds the two columns and a partial index for the monitor's scan
  (`down` drops them).
