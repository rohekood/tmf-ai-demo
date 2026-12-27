package rabbitmq

import (
	"context"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Allocation benchmarks for Client.CallRPC and the debug broadcaster.
// Reproduce: see services/self-service/docs/BFF_ALLOC_BASELINE.md.
//
// Client.CallRPC embeds the concrete *pkgrmq.RPCClient, which only works over a
// real AMQP connection (and production code is out of scope for this task), so
// the CallRPC benchmarks use the package's testcontainers broker (TestMain)
// with a minimal echo responder on a separate connection. The responder's own
// allocations are in the process-wide allocs/op; it only replays a prebuilt
// body. The broadcast benchmarks need no broker.

var (
	benchPayload = map[string]any{"id": "cust-1", "includeParty": true, "limit": 20}
	benchHeaders = map[string]any{"Authorization": "Bearer token", "user": "jane"}
	benchReply   = []byte(`{"id":"cust-1","name":"Jane Doe","partyId":"party-1","status":"active","segment":"residential","createdAt":"2026-01-02T03:04:05Z"}`)
)

// nopBroadcaster discards messages so only the CallRPC-side cost is measured.
type nopBroadcaster struct{}

func (nopBroadcaster) Broadcast(any) {}
func (nopBroadcaster) Active() bool  { return true }

// idleBroadcaster is a broadcaster with no debug client connected.
type idleBroadcaster struct{ nopBroadcaster }

func (idleBroadcaster) Active() bool { return false }

// startBenchResponder serves benchReply on exchange/routingKey over its own
// connection; the connection is closed when the benchmark ends.
func startBenchResponder(b *testing.B, exchange, routingKey string) {
	b.Helper()
	conn, err := amqp.Dial(brokerURL)
	if err != nil {
		b.Fatalf("dial responder: %v", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		b.Fatalf("responder channel: %v", err)
	}
	if err := ch.ExchangeDeclare(exchange, "topic", false, true, false, false, nil); err != nil {
		b.Fatalf("declare exchange: %v", err)
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		b.Fatalf("declare queue: %v", err)
	}
	if err := ch.QueueBind(q.Name, routingKey, exchange, false, nil); err != nil {
		b.Fatalf("bind: %v", err)
	}
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		b.Fatalf("consume: %v", err)
	}
	go func() {
		for d := range msgs {
			_ = ch.Publish("", d.ReplyTo, false, false, amqp.Publishing{
				ContentType:   "application/json",
				CorrelationId: d.CorrelationId,
				Body:          benchReply,
			})
		}
	}()
	b.Cleanup(func() { _ = conn.Close() })
}

func benchCallRPC(b *testing.B, bc Broadcaster) {
	const exchange, routingKey = "bench.exchange", "bench.rpc"
	startBenchResponder(b, exchange, routingKey)

	client, err := NewClient(brokerURL)
	if err != nil {
		b.Fatalf("new client: %v", err)
	}
	b.Cleanup(client.Close)
	if bc != nil {
		client.SetBroadcaster(bc)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	b.Cleanup(cancel)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := client.CallRPC(ctx, exchange, routingKey, benchPayload, benchHeaders); err != nil {
			b.Fatalf("CallRPC: %v", err)
		}
	}
}

// BenchmarkCallRPC is the plain RPC round trip (marshal, uuid, header maps,
// publish, reply) with no debug broadcaster.
func BenchmarkCallRPC(b *testing.B) { benchCallRPC(b, nil) }

// BenchmarkCallRPCWithBroadcaster adds the debug broadcast of request and reply
// (a debug client is connected).
func BenchmarkCallRPCWithBroadcaster(b *testing.B) { benchCallRPC(b, nopBroadcaster{}) }

// BenchmarkCallRPCNoDebugClient has the broadcaster wired (as in production) but
// no debug client connected: it must cost the same as BenchmarkCallRPC.
func BenchmarkCallRPCNoDebugClient(b *testing.B) { benchCallRPC(b, idleBroadcaster{}) }

// BenchmarkBroadcastRequest isolates the request-side debug broadcast cost
// (one marshal of the payload + id formatting), no broker.
func BenchmarkBroadcastRequest(b *testing.B) {
	c := &Client{broadcaster: nopBroadcaster{}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.broadcastRequest("bench.exchange", "bench.rpc", benchPayload, benchHeaders)
	}
}

// BenchmarkBroadcastReply isolates the reply-side debug broadcast cost
// (validity scan of the reply, carried as raw JSON), no broker.
func BenchmarkBroadcastReply(b *testing.B) {
	c := &Client{broadcaster: nopBroadcaster{}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.broadcastReply("bench.rpc", benchReply)
	}
}
