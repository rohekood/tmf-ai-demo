# BFF RPC path: allocation baseline

Baseline for GitHub issue #148 ("does the interface design minimise heap allocations?"), measured
on 2026-12-21 at origin/main `c306d8d`, before any optimisation. Later changes (for example
`bff-debug-broadcast-cost`, `bff-customer-enrichment-allocs`) re-run the same benchmarks and
record before/after in their PR.

## Reproduce

```bash
cd services/demo-ui/bff
# the rabbitmq package's TestMain starts a RabbitMQ testcontainer (needed by the CallRPC benchmarks);
# in the devcontainer the two TESTCONTAINERS_* variables are required
TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal TESTCONTAINERS_RYUK_DISABLED=true \
  go test -run '^$' -bench . -benchmem -count=5 ./internal/transport/...
```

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
| `BenchmarkGetCustomer` (enrichment: 2 RPCs, decode x2, re-marshal) | 102 | 4,535 | 64,999 |
| `BenchmarkCallRPC` (no broadcaster, real broker round trip) | 187 | 7,830 | 4,038,599 |
| `BenchmarkCallRPCWithBroadcaster` | 249 | 10,040 | 4,399,164 |
| `BenchmarkBroadcastRequest` (request-side debug cost only) | 28 | 1,131 | 19,271 |
| `BenchmarkBroadcastReply` (reply-side debug cost only) | 34 | 1,057 | 16,003 |

allocs/op and B/op were stable across the 5 runs (B/op varies by a few bytes on the CallRPC rows).

### Caveats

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

## Reading the numbers (issue #148)

- The `[]byte` return of `CallRPC` is not a cost centre: it is the amqp091 delivery body passed
  through. An `io.Writer` parameter would not remove it.
- A pass-through handler costs 9 allocs, about 0.7 KB.
- The debug broadcast adds 62 allocs (+33% allocs, +2.2 KB, +28% B/op) to every RPC, for
  every request, whether or not a debug client is connected.
- `GetCustomer` enrichment costs 76 more allocs and 3.2 KB than the same handler without it.
- The remaining ~185 allocs of a `CallRPC` are marshal, uuid, header maps and amqp091 framing; no
  single large item to attack.
