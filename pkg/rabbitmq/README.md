# pkg/rabbitmq

Shared RabbitMQ client: `Consumer`, `Publisher`, `RPCClient`.

## Consumer: dead-lettering and retry

Spec: `docs/design/01_architecture_eda.md` s.5.1-5.2.

| Handler outcome | Result |
|---|---|
| returns `nil` | ack |
| permanent error (`rabbitmq.Permanent(err)`, `rabbitmq.ErrPermanent`, an `encoding/json` `SyntaxError`/`UnmarshalTypeError`, or a PostgreSQL data exception, SQLSTATE class 22) | `Nack(requeue=false)` at once, the broker dead-letters it to the DLQ |
| any other error (transient) | retried in-process after 500ms, 1s, 2s (each attempt gets a fresh `WithMessageTimeout` context); after the 3rd retry `Nack(requeue=false)` to the DLQ |
| consumer closed while waiting to retry | left unacknowledged, the broker redelivers it |
| consumer closed with deliveries still buffered in the client | their handlers do not run; they stay unacknowledged and the broker redelivers them |

Options: `WithMaxRetries(n)` (default 3), `WithRetryBackoff(base)` (default 500ms, doubles per retry),
`WithDeadLetterExchange(name)`, `WithMessageTimeout(d)`.

`EffectiveRetryPolicy(opts ...ConsumerOption) RetryPolicy` returns the `MaxRetries` and `Backoff` a
consumer built with those options really applies (the defaults unless `WithMaxRetries` /
`WithRetryBackoff` override them). Options are opaque functions, so a service uses it in a test to
assert what its consumer retries with, e.g. when a cool-down is derived from the defaults.

Retry is in-process (the message stays unacked and the consumer is blocked for the backoff) rather
than a TTL retry queue or a republish with an attempt header: it needs no extra topology and cannot
lose or reorder the message. Handlers must stay idempotent (at-least-once delivery).

Mark errors that retrying cannot fix with `rabbitmq.Permanent(err)`; unmarked domain errors are retried.
`IsPermanent` also recognises, without a driver dependency, any wrapped error exposing `SQLState() string`
(`pgconn.PgError`) whose class is 22, so a database that rejects the value itself (`22P02` invalid uuid) is
dead-lettered at once, while connection loss, deadlock (`40P01`), serialization failure (`40001`), timeouts and
constraint violations (class 23, which callers such as the saga's active-cart race handle themselves) stay
transient. Services should still validate what they can before the database does, and mark an undecodable
payload or a request that can never be answered (no `replyTo`) permanent.

Class 22 dead letters do not always mean bad input. A code bug can raise them too: `22001` (value too long for
the column) and `22003` (numeric value out of range) are often a service writing a value its own schema cannot
hold. Before replaying such a dead letter, look at the SQLSTATE and the payload; if the cause is a code bug,
fix and deploy the service first, because replaying into the unfixed code only dead-letters the message again.
See "Replaying dead letters" below for the procedure.

### Prefetch and head-of-line blocking

`RABBITMQ_PREFETCH` is deliberately not exposed in the Helm charts: no service has needed a value other than
the default (10), and an unset chart value would add an env entry to every chart for nothing. To change it for
one service, set it through that chart's `env.extra` list (for example `- {name: RABBITMQ_PREFETCH, value: "5"}`); the library reads it at start-up.

The consumer sets a QoS prefetch of `DefaultPrefetch` (10) unacknowledged deliveries (`WithPrefetch(n)`, or the
`RABBITMQ_PREFETCH` environment variable for every consumer that does not set the option; `0` means unbounded).
Deliveries are still handled one at a time, so a prefetch above 1 only hides the broker round trip between
messages. The trade-off: while one handler is retrying (up to 3.5s of backoff, plus up to 4 x `WithMessageTimeout`
for a hung handler) the other prefetched deliveries sit unacknowledged on this replica and another replica cannot
take them; a smaller prefetch narrows that window, a larger one raises throughput. 10 bounds the stall and the
redelivery burst after a crash without a round trip per message. Parallel workers per queue were rejected for now:
they would reorder messages of one saga and need handlers that tolerate concurrent delivery. An RPC queue whose
handler retries can exceed the caller's timeout (`RPCClient.Request` takes a context): the caller gives up and
sees a timeout, the retry still runs; RPC handlers answer domain errors with an error reply and return only
transport failures, which are idempotent reads.

A service that reads its own deliveries (party-management's `Listener`, which needs the whole `amqp.Delivery` and
replies to RPC callers) cannot use `Consumer`; it applies the same policy with `rabbitmq.Retry(ctx, done, rabbitmq.DefaultRetryPolicy, fn, onRetry)`,
which `Consumer` itself is built on, and settles the delivery from the result (`ErrRetryAborted`: leave it unacked).

### Shutdown: a bounded wait for the running handler

`Close` stops dispatching at once (deliveries the client has buffered are left unacked for the broker to requeue, and a
retry backoff in progress is aborted), then waits up to `WithShutdownGrace(d)` (default `DefaultShutdownGrace`, 5s) for
the one handler that is running to finish and send its ack, and then closes the channel. A handler that succeeds inside
the grace is acked, so a deploy no longer redelivers it; one that overruns is abandoned and redelivered as after a crash.
`WithShutdownGrace(0)` closes without waiting. The wait is also skipped, or cut short, when the channel or connection
is already closed or dies during it (the ack can no longer be sent and the broker has requeued the message), so a
`Supervisor` reconnect after connection loss is never delayed by a blocked handler. Do not call `Close` from one of the
consumer's own handlers: it would wait for that handler, that is for itself, and sit out the whole grace (bounded, no
deadlock) before closing the channel; signal another goroutine to close it instead.

The wait applies per consumer and only while a handler is running, so the worst case for a service that closes several
consumers in sequence is one grace each (shopping-cart and assurance: 4 x 5s = 20s; plus 5s of HTTP shutdown in
customer-management and party-management). That stays under the pod's `terminationGracePeriodSeconds` (30s by default),
and a handler's `WithMessageTimeout` already bounds how long it can run. Keep the sum below that limit when adding
consumers to a service, or lower `WithShutdownGrace`.
A test that calls `Close` and then asserts queue depth is therefore deterministic for a handler that has returned.

### Queue topology and who creates it

For queue `Q` the consumer declares (non-passive mode, i.e. local/dev):

1. fanout exchange `Q.dlx` (durable),
2. queue `Q.dlq` (durable) bound to `Q.dlx`,
3. queue `Q` (durable) with argument `x-dead-letter-exchange=Q.dlx`.

Two options add queue arguments: `WithQueueMessageTTL(d)` puts `x-message-ttl` on `Q` (for RPC queues whose
callers time out; expired messages are dead-lettered) and `WithDeadLetterQueueMaxLength(n)` puts
`x-max-length` on `Q.dlq` (keeps the newest n). `QueueArguments(Q, opts...)` reports what a consumer declares;
`topologytest` compares it with `definitions.json`. Changing them on an existing queue means deleting and
recreating it (RabbitMQ refuses the redeclare).

With `RABBITMQ_PASSIVE_DECLARE=true` (production) nothing is declared: the queue is only checked for
existence, so the topology must be provisioned externally with exactly those names and arguments.

RabbitMQ rejects redeclaring an existing queue with different arguments (`PRECONDITION_FAILED`, surfaced
as `failed to declare queue`). Consequences:

* docker compose: `scripts/rabbitmq/definitions.json` provisions the pkg-consumed queues with the DLX
  argument (plus their `.dlx`/`.dlq`), matching what the consumer declares. A stale `rabbitmq_data` volume
  from before this change needs `docker compose down -v`.
* production (tmf-gitops, `clusters/dev/release/rabbitmq`): every pkg-consumed queue `<queue>` needs
  `x-dead-letter-exchange: <queue>.dlx` on its `Queue` object, a durable fanout `Exchange <queue>.dlx`, a
  `Queue <queue>.dlq` and a `Binding`. The gitops board task `rabbitmq-per-queue-dlx` (tmf-gitops PR #32,
  merged) added them for `customer_rpc_queue`, `q.pocv.saga`, `q.pocv.rpc`, `catalog_commands`,
  `catalog_queries`, `catalog_rpc_queue`, `q.qual.command`, `q.qual.rpc`, `q.cart.commands`,
  `q.cart.catalog.sync` and `q.cart.rpc.v2`; `q.bff.events` was dropped there (the bff uses per-replica
  exclusive queues, tmf-gitops PR #30). Queue arguments are immutable, so the live queues only get the
  argument when the owner runs that task's maintenance-window recreate (delete the `Queue` objects with the
  services scaled down, resume Flux). Until then the live queues have no DLX: passive mode still starts, but failed
  messages are dropped as before (retry works regardless). The older customer/party queues use the shared
  `tmf.dlx`/`customer.dlq`/`party.dlq`; they are not pkg consumers and are unchanged.
  `scripts/check-rabbitmq-gitops-sync.sh <tmf-gitops checkout>` reports any difference between
  `definitions.json` and the gitops objects, including a deployed service's queue that lacks its
  `.dlx`/`.dlq` chain (it does not see the live broker, so it cannot say the recreate happened).

### Replaying dead letters

A dead letter sits in `<queue>.dlq` until someone acts: nothing replays it automatically, and the
DLQ-depth alert is tracked on the tmf-gitops board (`rabbitmq-queue-metrics-dlq-alerts`). The steps:

1. **Read why it is there.** The broker stamps each dead-lettered message with the `x-death` header, an
   array of tables, one per (queue, reason): `queue` (the queue it died in, `<queue>`), `reason`
   (`rejected` = the consumer's `Nack(requeue=false)`, i.e. a permanent error or the retries exhausted;
   `expired` = `WithQueueMessageTTL`), `count` (how many times it died there), `exchange` and
   `routing-keys` (where it was originally published), `time`. `x-first-death-queue`, `x-first-death-reason`
   and `x-first-death-exchange` repeat the first death. The header does not carry the handler's error: the consumer logs it as
   `Failed to process message, dead-lettering` (fields `error`, `queue`, `routingKey`, `attempts`, `permanent`), so
   match the log line on the queue and the `x-death` `time`; the AMQP `correlationId` of the message is in the
   `[DEBUG] Message received on queue` log line. Because the DLX is a fanout
   without `x-dead-letter-routing-key`, the original routing key is kept, and a `count` above 1 means an
   earlier replay died again. View it in the management UI (queue page, "Get messages", requeue) or
   `rabbitmqadmin get queue=<queue>.dlq ackmode=ack_requeue_true count=10`.
2. **Fix the cause first.** A message that was invalid stays invalid: replaying it only adds a `count`. For a
   SQLSTATE class 22 dead letter check the note above (a code bug needs a deploy first).
3. **Decide whether to replay at all.** `expired` messages of an RPC queue (`q.*.rpc*`, `catalog_rpc_queue`,
   `customer_rpc_queue`) were requests whose caller timed out long ago and whose `replyTo` queue is gone (the
   properties are kept, so the reply goes nowhere): purge them instead. Commands and events (`catalog_commands`,
   `q.cart.commands`, `q.pocv.saga`, ...) are worth replaying. A `.dlq` with `WithDeadLetterQueueMaxLength` keeps
   only the newest n and silently drops older ones (the DLQ itself has no DLX).
4. **Replay to the consumer's own queue through the default exchange** (routing key = queue name), never back
   through the original exchange: a topic or fanout exchange also feeds every other queue bound to that key,
   which would see the event twice.
   * Preferred, a shovel (management UI "Move messages" on the DLQ page, or
     `rabbitmqctl set_parameter shovel replay-dlq '{"src-protocol":"amqp091","src-uri":"amqp:///%2F","src-queue":"<queue>.dlq","dest-protocol":"amqp091","dest-uri":"amqp:///%2F","dest-queue":"<queue>","src-delete-after":"queue-length","ack-mode":"on-confirm"}'`;
     the vhost is `/` in compose and `tmf` in gitops: `-p tmf`, `amqp:///tmf`). A message leaves the DLQ only
     after the consumer queue confirmed it, and properties and headers (including `x-death`) are kept. Needs the
     `rabbitmq_shovel` and `rabbitmq_shovel_management` plugins: enabled in the compose image
     (`scripts/rabbitmq/Dockerfile`); on the dev broker see the tmf-ai-demo task
     `raise-gitops-rabbitmq-shovel-plugins-followups`. Clear the parameter afterwards
     (`rabbitmqctl clear_parameter shovel replay-dlq`) if it is still listed.
   * Fallback, a republish script: `rabbitmqadmin get ... ackmode=ack_requeue_true` into a file,
     `rabbitmqadmin publish exchange=amq.default routing_key=<queue> properties='{"delivery_mode":2}' payload=...`
     for each, verify, and only then purge the DLQ. Never ack-and-remove first: a failure in between loses the
     message. This path keeps the body only (not headers or `correlationId`), so an RPC request replayed this way
     cannot be matched to a caller. The full worked procedure with the purge check is in
     `services/order-decomposition/docs/ARCHITECTURE.md` ("Replaying the dead letters").
5. **Idempotency caveat.** Delivery is at-least-once, and a replay adds another delivery of a message whose
   first attempt may have partly succeeded before it died (a side effect done, the ack lost), so replay only
   handlers that tolerate a duplicate. Creates that carry no id are made idempotent with `DeriveCreateID`, and
   only when the replayed message still has its original AMQP `correlationId` (the shovel keeps it; the
   `rabbitmqadmin` fallback does not, so the replay creates a second row). Replaying several messages of one flow
   can reorder them relative to newer live traffic: replay in the order they died (oldest `x-death[0].time`
   first) and do not replay a message that a newer one has since superseded.
6. **Check afterwards.** The DLQ is empty (or holds only new dead letters) and no message comes back with a
   higher `x-death` `count`.

## Idempotent creates: `DeriveCreateID`

A create command is redelivered when a consumer crashes or nacks before the ack, and
retried by the consumer's retry path. `DeriveCreateID(scope, correlationID)` gives such a
create a stable id, so the repeat maps onto the row the first delivery inserted instead of
inserting a second one.

- **What it derives:** a UUIDv5 (fixed namespace) of `scope + "|" + correlationID`. `scope`
  is the entity kind, for example `catalog.offering` or `party.individual`, so two different
  kinds created from one correlation id still get different ids.
- **Which correlation id:** the AMQP correlation id of the delivery (`d.CorrelationId`, or
  `ContextKeyAMQPCorrelationID` in a context), which `RPCClient` sets to a fresh UUID per
  request and which is identical on a redelivery. Not the `X-Correlation-ID` header: it
  is propagated across the commands of one flow and would give two creates in that flow
  the same id.
- **Scope of use:** consumers call it only where the payload carries no id
  (customer-management, party-management) or ignores it (product-catalog-management). A
  caller-supplied id is used as given. The consumer then treats a primary key violation on
  the derived id as a redelivery and replies with the stored row; if no such row exists the
  violation is something else and the original error is returned.
- **Empty correlation id:** a message published without one (the RPC client's fire-and-forget
  publish sets none) has nothing stable to derive from, so a random id is returned and a
  redelivery still creates a duplicate. `Publisher.Publish` instead copies the flow-wide
  `X-Correlation-ID` header into the AMQP correlation id, so a create sent that way would share
  one id across a flow (see the reuse caveat).
- **Reuse caveat:** the same correlation id and scope always give the same id. A publisher that
  reuses one correlation id for two different creates of the same kind gets the first row back
  for the second. Every publisher must use a fresh correlation id per create.

## Publisher guarantees

`Publisher.Publish` and `PublishToQueue` use publisher confirms: they return only after the broker
acked the message, and return an error on a nack (`ErrNacked`), a missing exchange, or no confirm
before the context deadline (at most 5s). `Publish(rabbitmq.WithMandatory(ctx), ...)` is mandatory
(never on the default exchange, which carries RPC replies): a message no queue is bound for fails
with `ErrUnroutable`. It is opt-in because a topic exchange legitimately drops events nobody
subscribes to. After the broker
closes the channel the next publish reopens it; a publisher created with `NewPublisher` also
redials after a connection loss (one created with `NewPublisherWithConnection` only reopens the
channel on the caller's connection). `Close` keeps its 2s deadline and returns nil when already
closed; publishing after `Close` fails with `amqp.ErrClosed`.

### Keeping definitions.json in step with the consumers

`pkg` cannot import the services, so each service proves its own consumers (`pkg/rabbitmq/topologytest`):
its test swaps the constructor seam it already has (`newConsumerFunc` and the like) for
`topologytest.Recorder`, runs the service's real setup, and calls `topologytest.AssertConsumes(t, &rec, "<queue>", ...)`.
The queues are recorded from the real constructor calls, so call sites may use helpers, constants or config.
`AssertConsumes` fails when the recorded queues differ from the listed ones (a consumer added or dropped without
updating the test) and when a queue is missing from `scripts/rabbitmq/definitions.json`, is not durable, lacks the
`x-dead-letter-exchange=<queue>.dlx` argument (or has arguments other than the ones the recorded consumer options declare, on the queue or its `.dlq`), or lacks its `.dlx` fanout exchange, `.dlq` queue or binding.
`TestEveryServiceConsumerGoesThroughARecordedSeam` fails when a service source file other than the known seams
references `rabbitmq.NewConsumer(WithConnection)`, so a consumer cannot be built around the recorded seam. A new
consuming service therefore needs a constructor seam, a topology test and an entry in that test's `recordedSeams`.

### Broker connection names in a service test

A service test that runs against a real broker and wants to see its named connections
(`rabbitmq.DialNamed`, `WithConnectionName`) calls `rabbittest.ConnectionNames(base)` or
`rabbittest.AwaitConnectionName(base, want, timeout, poll)` with the management API URL. They use a client with
a 10s request timeout, so a hung management API fails the test instead of stalling it. `rabbittest` is
stdlib-only and imported only from `_test.go` files.

### RPC replies during a reconnect

A handler's reply is published through the service's `Publisher`. While the publisher is redialling
after a connection loss the publish fails and the handler returns that error (the request is then
retried or dead-lettered like any transient handler error). The reply is **not** held back until the
publisher is back: the RPC caller owns the deadline (`RPCClient.Request` takes a context) and sees a
timeout or `ErrReconnecting` if the window outlasts it, and may retry (RPC handlers are idempotent
reads). Outbox events, in contrast, are kept and retried by the outbox workers. A bounded wait in
the reply path was rejected: it would hold a consumer goroutine (and its unacked message) for the
whole outage while the caller has usually already given up, and the caller's timeout is the
contract that bounds it anyway.

## Supervisor

`Supervise` keeps a service's consumers alive across broker connection losses (it redials and runs
the service's `SetupFunc` again). Redials back off exponentially with jitter (`ExponentialBackoff`,
1s doubling to 30s, restarting after every loss; `WithSuperviseBackoff` / `WithSuperviseRetryDelay`
replace it). `Close` does not wait for a redial in flight: a dial stuck on a black-holed address
is abandoned and its connection, if it ever arrives, is closed.

### Repeating the suite under `-race`

The connection-watcher tests (`progress_test.go`) swap package-level seams (`notifyConnClose`,
`watcherDone`, `releaseConnHook`); they do it through `armSeams`, which waits for watchers left by
earlier tests, writes the seams under the registry lock, and waits for its own watchers before
restoring them. To repeat the suite for flakes, run one `-cpu` value per command (the package takes
about 90s per pass without `-race` and about 85s per pass with it, plus the broker start):

```sh
export TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal  # devcontainer only
go test -race -count=3 -shuffle=on -cpu=1 -timeout 9m ./pkg/rabbitmq   # ~260s idle
go test -race -count=3 -shuffle=on -cpu=4 -timeout 9m ./pkg/rabbitmq
```

Running `-cpu=1,4` in a single command doubles that (about 9 minutes idle, more under load), so
use `-timeout 20m` if you do.

### Guard tests need the full monorepo checkout

`import_guard_test.go` here and `topologytest/seams_test.go` scan the services' sources by relative path, so they fail when
`pkg` is tested outside the monorepo. See "Repo-scanning guard tests in `pkg` need the full checkout" in `docs/ARCHITECTURE.md`.

No CI workflow runs `go test` for `pkg` or the services yet, so these guards run only locally and in the harness until the
Go CI job tracked by `task/ci-quality-gates.json` lands.
