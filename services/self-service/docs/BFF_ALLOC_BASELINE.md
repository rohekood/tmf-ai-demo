# BFF RPC path: allocation baseline

Baseline for GitHub issue #148 ("does the interface design minimise heap allocations?"), measured
on 2026-12-21 at origin/main `c306d8d`, before any optimisation. Later changes (for example
`bff-debug-broadcast-cost`, `bff-customer-enrichment-allocs`) re-run the same benchmarks and
record before/after in their PR.

## Reproduce

```bash
cd services/self-service/bff
# the rabbitmq package's TestMain starts a RabbitMQ testcontainer (needed by the CallRPC benchmarks);
# in the devcontainer the two TESTCONTAINERS_* variables are required
TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal TESTCONTAINERS_RYUK_DISABLED=true \
  go test -run '^$' -bench . -benchmem -count=5 ./internal/transport/...
```

Broker-free subset (the cheap, repeatable one; no `TESTCONTAINERS_*` variables needed for the
handler benchmarks):

```bash
cd services/self-service/bff
go test -run '^$' -bench 'ListOfferings|GetCustomer|BroadcastRequest|BroadcastReply' -benchmem -count=5 \
  ./internal/transport/http/        # handler benchmarks only: no container at all
```

Do not use the bare pattern `Broadcast`: it also matches `BenchmarkCallRPCWithBroadcaster`, which
needs a broker and fails without one. The `BroadcastRequest` and `BroadcastReply` benchmarks do not
use a broker themselves, but they live in the `rabbitmq` package, whose `TestMain` starts a RabbitMQ
container even when `-bench` filters everything else out. So to run those two you still need a
container runtime (and the `TESTCONTAINERS_*` variables in the devcontainer); to avoid the
container entirely, run only `./internal/transport/http/`.

Compare two runs with `benchstat old.txt new.txt` (golang.org/x/perf/cmd/benchstat).

Benchmarks: `internal/transport/http/rpc_alloc_bench_test.go` (handlers over an in-process fake RPC
client, no broker) and `internal/transport/rabbitmq/client_alloc_bench_test.go` (`Client.CallRPC`
and the debug broadcast).

## Results

Median of 5 runs (`-count=5`), AMD Ryzen 9 3900X, Go 1.26, GOMAXPROCS=24.

| Benchmark | allocs/op | B/op | ns/op (median) |
|---|---:|---:|---:|
| `BenchmarkListOfferings` (pass-through handler, 3-offering reply) | 9 | 688 | 7,299 |
| `BenchmarkGetCustomerNoEnrichment` (customer without `partyId`) | 26 | 1,320 | 27,172 |
| `BenchmarkGetCustomer` (enrichment: 2 RPCs, decode x2, re-marshal; see "After" below for the optimised path) | 102 | 4,535 | 64,999 |
| `BenchmarkCallRPC` (no broadcaster, real broker round trip) | 187 | 7,830 | 4,038,599 |
| `BenchmarkCallRPCWithBroadcaster` | 249 | 10,040 | 4,399,164 |
| `BenchmarkBroadcastRequest` (request-side debug cost only) | 28 | 1,131 | 19,271 |
| `BenchmarkBroadcastReply` (reply-side debug cost only) | 34 | 1,057 | 16,003 |

allocs/op and B/op were stable across the 5 runs (B/op varies by a few bytes on the CallRPC rows).

### Caveats

- **Wording note.** The parent task `bff-alloc-benchmarks` said "no broker" for the `CallRPC`
  benchmarks, but they use the testcontainers broker (see below). Tasks reusing that wording
  should say "no external broker needed beyond the testcontainers one", or avoid the claim.

- **allocs/op is the stable metric; ns/op is machine- and load-dependent.** The ns/op column in
  the table above was measured on a loaded machine. Re-measured on a quieter host (load average
  about 5 on 24 threads, 2026-12-21, `-count=5`), the broker-free rows were 3-5x lower:
  `ListOfferings` ~0.9 us (vs 7.3), `GetCustomer` ~13 us (vs 65), `GetCustomerNoEnrichment` ~3.6 us
  (vs 27), `BroadcastRequest` ~3.4 us (vs 19), `BroadcastReply` ~3.7 us (vs 16). The `CallRPC`
  rows (broker round trip) were not re-measured. Compare ns/op only between runs on the same
  host under similar load. On that re-run allocs/op for `ListOfferings` (9), `BroadcastRequest`
  (28) and `BroadcastReply` (34) were identical; `GetCustomer` and `GetCustomerNoEnrichment` read
  105 and 29 (vs 102 and 26 in the table), a small drift from main having moved since `c306d8d`,
  so re-run before and after any change rather than comparing against this table.
- **ns/op is noisy.** The machine is shared with other agents and containers: the 5 runs of one
  benchmark differ by up to 2x (for example `GetCustomer` 51 to 117 microseconds, `CallRPC` 3.1 to
  5.1 ms). Trust allocs/op and B/op; treat ns/op as order of magnitude. `CallRPC` time is
  dominated by the broker round trip.
- **`CallRPC` uses a real broker.** `Client` embeds the concrete `*pkgrmq.RPCClient`, so it cannot
  run against an in-process fake without a production change (out of scope for the benchmark
  task). The benchmarks use the package's testcontainers RabbitMQ with a minimal echo responder
  (separate connection, replays a prebuilt body). allocs/op is process-wide, so it includes the
  amqp091 client reader and the responder's publish path; the 62-alloc delta between the two
  `CallRPC` rows equals `BroadcastRequest` + `BroadcastReply` (28 + 34), which isolates the
  broadcaster cost exactly.
- The handler benchmarks reuse one request and a discarding `ResponseWriter`, so they measure the
  handler and not `httptest` setup.

## After `bff-customer-enrichment-allocs`

Same benchmarks (`-bench GetCustomer -benchmem -count=5`, broker-free command above), same host,
measured immediately before and after the change on origin/main `d8866e6` (GetCustomer already
uses `writeServiceReply`). allocs/op and B/op were identical across all 5 runs; ns/op is the
median and only comparable within this pair of runs.

| Benchmark | allocs/op before | allocs/op after | B/op before | B/op after | ns/op before | ns/op after |
|---|---:|---:|---:|---:|---:|---:|
| `BenchmarkGetCustomer` (enrichment) | 105 | 48 | 4,701 | 3,371 | 13,496 | 10,145 |
| `BenchmarkGetCustomerNoEnrichment` | 29 | 14 | 1,488 | 1,016 | 3,582 | 2,626 |

What changed: the party reply is decoded into a four-field struct (`@type`, `givenName`,
`familyName`, `tradingName`, plus `error` for the envelope check) instead of a `map[string]any`,
and the customer reply is no longer round-tripped through `map[string]any`. A typed probe reads
only `partyId`; when enrichment applies, `partyType` and `partyName` are spliced onto the end of
the original customer bytes. A customer that already carries a `partyType` or `partyName` key
takes a rare fallback (`map[string]json.RawMessage`, keys replaced, re-encoded) so the key is not
duplicated. Response JSON is semantically identical (key order of the spliced path: original
order, then `partyType`, `partyName`); pinned by `TestGetCustomer_EnrichmentCharacterisation`.
The remaining 48 allocs are mostly the fake-RPC/handler baseline (context timeout, header map,
payload maps), the two JSON decodes and two string marshals.

## After `bff-customer-enrichment-allocs-followups`

The struct-based decode of the first optimisation matched keys case-insensitively (a customer
key `PartyId`, or a party key `Error`/`@TYPE`, behaved differently from the original
`map[string]any` code). Enrichment now scans the top-level members of the customer and party
replies itself (`scanTopLevel`: exact key match, escaped keys such as `"party\u0054ype"` decoded,
no allocation for keys without escapes, last duplicate wins), so matching is exact again and an
escaped `partyType`/`partyName` key is detected and replaced instead of duplicated. Pinned by
`TestEnrichSplice_*` and the differential `FuzzEnrichMatchesLegacy` (seed corpus runs in
`go test`) in `customer_enrichment_splice_test.go`.

Same command and host as above, `-count=5`, before = origin/main `4a3db6c`; allocs/op and B/op
were identical across the 5 runs, ns/op is the median.

| Benchmark | allocs/op before | allocs/op after | B/op before | B/op after | ns/op before | ns/op after |
|---|---:|---:|---:|---:|---:|---:|
| `BenchmarkGetCustomer` (enrichment) | 48 | 36 | 3,371 | 2,781 | 10,167 | 6,512 |
| `BenchmarkGetCustomerNoEnrichment` | 14 | 11 | 1,016 | 848 | 2,731 | 2,152 |

## After `bff-debug-broadcast-cost`

Before = origin/main `4649191` (a pristine `git archive` copy), after = this change, same host and
the same command (`-bench 'CallRPC|BroadcastRequest|BroadcastReply' -benchmem -count=5`, needs the
testcontainers broker). allocs/op and B/op were stable across the 5 runs (the broker-bound rows
vary by a few bytes); ns/op is the median and only comparable within this pair of runs
(`CallRPC` is dominated by the broker round trip and noisy).

| Benchmark | allocs/op before | allocs/op after | B/op before | B/op after | ns/op before | ns/op after |
|---|---:|---:|---:|---:|---:|---:|
| `BenchmarkCallRPCWithBroadcaster` (debug client connected) | 249 | 203 | 10,030 | 8,635 | ~1.43M | ~1.31M |
| `BenchmarkCallRPCNoDebugClient` (broadcaster wired, nobody watching; new) | n/a (was 249) | 187 | n/a (was 10,030) | 7,823 | n/a | ~1.7M |
| `BenchmarkCallRPC` (no broadcaster) | 187 | 187 | 7,823 | 7,823 | ~1.3M | ~1.4M |
| `BenchmarkBroadcastRequest` | 28 | 12 | 1,131 | 522 | 3,557 | 2,100 |
| `BenchmarkBroadcastReply` | 34 | 4 | 1,057 | 248 | 4,487 | 991 |

What changed: with no `/ws/debug` client the broadcast path is a single atomic read (0 allocs), so
an RPC costs exactly the no-broadcaster 187 allocs instead of 249 (-62 allocs, -2.2 KB). With a
client connected, the request payload is encoded once and the reply is carried as `json.RawMessage`
after a validity scan (no `map[string]any` decode and re-encode), which takes the two broadcast
halves from 62 to 16 allocs; the hub's own encode of the message happens only for a connected
client and is not in these rows (the benchmarks use a discarding broadcaster). The `Hub.Broadcast`
send is non-blocking (a full queue drops and counts the message). ns/op of the `CallRPC` rows is
within broker-round-trip noise; trust allocs/op.

## Reading the numbers (issue #148)

- The `[]byte` return of `CallRPC` is not a cost centre: it is the amqp091 delivery body passed
  through. An `io.Writer` parameter would not remove it.
- A pass-through handler costs 9 allocs, about 0.7 KB.
- The debug broadcast adds 62 allocs (+33% allocs, +2.2 KB, +28% B/op) to every RPC, for
  every request, whether or not a debug client is connected.
- `GetCustomer` enrichment cost 76 more allocs and 3.2 KB than the same handler without it at the
  baseline; after `bff-customer-enrichment-allocs` it costs 34 more allocs and 2.4 KB.
- The remaining ~185 allocs of a `CallRPC` are marshal, uuid, header maps and amqp091 framing; no
  single large item to attack.
