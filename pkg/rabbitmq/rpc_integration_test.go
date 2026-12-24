package rabbitmq_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcRabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/pkg/rabbitmq"
)

var (
	amqpURL         string
	rabbitContainer *tcRabbitmq.RabbitMQContainer
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	// Start RabbitMQ container
	rmq, err := tcRabbitmq.Run(ctx,
		"rabbitmq:3.12-management",
		tcRabbitmq.WithAdminPassword("guest"),
		tcRabbitmq.WithAdminUsername("guest"),
	)
	if err != nil {
		log.Fatalf("failed to start rabbitmq: %v", err)
	}
	rabbitContainer = rmq

	amqpURL, err = rmq.AmqpURL(ctx)
	if err != nil {
		log.Fatalf("failed to get amqp url: %v", err)
	}

	// Run tests
	code := m.Run()

	// Cleanup
	if err := rmq.Terminate(ctx); err != nil {
		log.Printf("failed to terminate rabbitmq: %v", err)
	}

	os.Exit(code)
}

func TestRPCClient_DefaultDirectReplyTo(t *testing.T) {
	// Default behavior uses RabbitMQ direct reply-to pseudo-queue.
	client1, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client1.Close() }()

	client2, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client2.Close() }()

	assert.Equal(t, rabbitmq.DirectReplyToQueue, client1.ReplyQueue())
	assert.Equal(t, rabbitmq.DirectReplyToQueue, client2.ReplyQueue())
}

func TestRPCClient_RequestReply(t *testing.T) {
	// Create RPC client with custom exchange
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithExchange("ex.test.rpc"))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Setup a mock responder
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	// Declare the exchange
	err = ch.ExchangeDeclare("ex.test.rpc", "topic", true, false, false, false, nil)
	require.NoError(t, err)

	// Declare and bind request queue
	q, err := ch.QueueDeclare("q.test.rpc.requests", false, true, false, false, nil)
	require.NoError(t, err)

	err = ch.QueueBind(q.Name, "test.ping", "ex.test.rpc", false, nil)
	require.NoError(t, err)

	// Consume requests and respond
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	// Start responder goroutine
	go func() {
		for d := range msgs {
			// Echo back the request with "pong" response
			var req map[string]string
			if err := json.Unmarshal(d.Body, &req); err != nil {
				log.Printf("failed to unmarshal request: %v", err)
				continue
			}

			response := map[string]string{
				"response": "pong",
				"echo":     req["message"],
			}
			respBody, _ := json.Marshal(response)

			if err := ch.PublishWithContext(context.Background(),
				"",        // default exchange
				d.ReplyTo, // reply to the client's queue
				false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          respBody,
				}); err != nil {
				log.Printf("failed to publish response: %v", err)
			}
		}
	}()

	// Send RPC request
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	payload := map[string]string{"message": "hello"}
	respBytes, err := client.Request(ctx, "test.ping", payload)
	require.NoError(t, err)

	var resp map[string]string
	err = json.Unmarshal(respBytes, &resp)
	require.NoError(t, err)

	assert.Equal(t, "pong", resp["response"])
	assert.Equal(t, "hello", resp["echo"])
}

func TestRPCClient_RequestWithHeaders(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	// Use default exchange with direct routing to queue
	q, err := ch.QueueDeclare("q.test.headers", false, true, false, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	receivedHeaders := make(chan amqp.Table, 1)

	go func() {
		for d := range msgs {
			receivedHeaders <- d.Headers

			// Send response
			if err := ch.PublishWithContext(context.Background(),
				"", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          []byte(`{"ok": true}`),
				}); err != nil {
				log.Printf("failed to publish response: %v", err)
			}
		}
	}()

	// Create context with values
	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderCorrelationID), "test-corr-123")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUser), "test-user")

	// Send request with additional headers
	customHeaders := map[string]any{
		"X-Custom-Header": "custom-value",
	}

	_, err = client.RequestWithHeaders(ctx, "", q.Name, map[string]string{"test": "data"}, customHeaders)
	require.NoError(t, err)

	// Check received headers
	select {
	case headers := <-receivedHeaders:
		assert.Equal(t, "test-corr-123", headers["X-Correlation-ID"])
		assert.Equal(t, "test-user", headers["user"])
		assert.Equal(t, "custom-value", headers["X-Custom-Header"])
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout waiting for headers")
	}
}

func TestRPCClient_Timeout(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err = client.RequestWithHeaders(ctx, "", "non.existent.queue", map[string]string{}, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRPCClient_StringResponseNotUnwrapped(t *testing.T) {
	// Regression: a response body that is a JSON string (starts with '"') must be
	// returned verbatim, not unwrapped. Verifies the double-marshal workaround is gone.
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	q, err := ch.QueueDeclare("q.test.string.response", false, true, false, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			// Reply with a plain JSON string value (not an object).
			body, _ := json.Marshal("hello")
			if err := ch.PublishWithContext(context.Background(),
				"", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          body,
				}); err != nil {
				log.Printf("failed to publish: %v", err)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	resp, err := client.RequestWithHeaders(ctx, "", q.Name, map[string]string{}, nil)
	require.NoError(t, err)

	var decoded string
	require.NoError(t, json.Unmarshal(resp, &decoded))
	assert.Equal(t, "hello", decoded)
}

func TestRPCClient_ContextCancellation(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel immediately
	cancel()

	_, err = client.RequestWithHeaders(ctx, "", "some.queue", map[string]string{}, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRPCClient_MultipleClientsIsolation(t *testing.T) {
	// Verify that replies go to the correct client even with multiple clients
	client1, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client1.Close() }()

	client2, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client2.Close() }()

	// Setup responder that echoes client identifier
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	q, err := ch.QueueDeclare("q.test.isolation", false, true, false, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			var req map[string]string
			if err := json.Unmarshal(d.Body, &req); err != nil {
				log.Printf("failed to unmarshal: %v", err)
				continue
			}

			// Echo back the client ID
			response := map[string]string{"clientId": req["clientId"]}
			respBody, _ := json.Marshal(response)

			if err := ch.PublishWithContext(context.Background(),
				"", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          respBody,
				}); err != nil {
				log.Printf("failed to publish: %v", err)
			}
		}
	}()

	ctx := context.Background()

	// Send concurrent requests from both clients
	done := make(chan struct{}, 2)

	go func() {
		resp, err := client1.RequestWithHeaders(ctx, "", q.Name, map[string]string{"clientId": "client1"}, nil)
		require.NoError(t, err)
		var r map[string]string
		_ = json.Unmarshal(resp, &r)
		assert.Equal(t, "client1", r["clientId"])
		done <- struct{}{}
	}()

	go func() {
		resp, err := client2.RequestWithHeaders(ctx, "", q.Name, map[string]string{"clientId": "client2"}, nil)
		require.NoError(t, err)
		var r map[string]string
		_ = json.Unmarshal(resp, &r)
		assert.Equal(t, "client2", r["clientId"])
		done <- struct{}{}
	}()

	// Wait for both to complete
	<-done
	<-done
}

func TestRPCClient_SingleClientHighConcurrency(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			var req struct {
				ID int `json:"id"`
			}
			if err := json.Unmarshal(d.Body, &req); err != nil {
				log.Printf("failed to unmarshal request: %v", err)
				continue
			}

			respBody, _ := json.Marshal(map[string]int{"id": req.ID})
			if err := ch.PublishWithContext(context.Background(),
				"", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          respBody,
				}); err != nil {
				log.Printf("failed to publish response: %v", err)
			}
		}
	}()

	const requests = 200
	errCh := make(chan error, requests)
	var wg sync.WaitGroup

	for i := 0; i < requests; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			resp, err := client.RequestWithHeaders(ctx, "", q.Name, map[string]int{"id": i}, nil)
			if err != nil {
				errCh <- err
				return
			}

			var decoded struct {
				ID int `json:"id"`
			}
			if err := json.Unmarshal(resp, &decoded); err != nil {
				errCh <- err
				return
			}
			if decoded.ID != i {
				errCh <- fmt.Errorf("id mismatch: got %d want %d", decoded.ID, i)
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for callErr := range errCh {
		require.NoError(t, callErr)
	}
}

func TestRPCClient_WithPoolSize(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithPoolSize(4))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			if err := ch.PublishWithContext(context.Background(),
				"", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          []byte(`{"ok":true}`),
				}); err != nil {
				log.Printf("failed to publish: %v", err)
			}
		}
	}()

	const concurrency = 8
	var wg sync.WaitGroup
	errCh2 := make(chan error, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := client.RequestWithHeaders(ctx, "", q.Name, map[string]string{}, nil)
			if err != nil {
				errCh2 <- err
			}
		}()
	}

	wg.Wait()
	close(errCh2)
	for e := range errCh2 {
		require.NoError(t, e)
	}
}

func TestRPCClient_ReconnectDrainsInFlight(t *testing.T) {
	// Verifies that in-flight RPC calls receive ErrReconnecting when the connection drops.
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Start a request to a non-existent queue (it will never reply).
	callDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.Request(ctx, "q.never.replies", map[string]string{})
		callDone <- err
	}()

	require.Eventually(t, func() bool { return client.PendingCount() == 1 }, 3*time.Second, 5*time.Millisecond,
		"the request must be registered as pending before the drop")

	// Force-close the underlying connection to simulate a broker drop.
	client.Connection().Close() //nolint:errcheck

	select {
	case err := <-callDone:
		require.Error(t, err)
		assert.ErrorIs(t, err, rabbitmq.ErrReconnecting)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight call did not receive error after connection drop")
	}
}

func TestRPCClient_ReconnectFullCycle(t *testing.T) {
	// Full cycle: connection drop → ErrReconnecting for in-flight → automatic reconnect → calls succeed.
	// The broker (testcontainer) stays running; only the client's TCP connection is force-closed.
	// reconnectLoop redials the same URL and recovers transparently.
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Dedicated responder connection (independent of the client, so it survives the client reconnect).
	respConn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = respConn.Close() }()

	respCh, err := respConn.Channel()
	require.NoError(t, err)
	defer func() { _ = respCh.Close() }()

	q, err := respCh.QueueDeclare("q.test.reconnect.cycle", false, true, false, false, nil)
	require.NoError(t, err)

	msgs, err := respCh.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			_ = respCh.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          []byte(`{"ok":true}`),
				})
		}
	}()

	// Phase 1 — verify the client works before the drop.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel1()
	_, err = client.Request(ctx1, q.Name, map[string]string{})
	require.NoError(t, err, "pre-drop request must succeed")

	// Phase 2 — drop the connection; an in-flight call must get ErrReconnecting immediately.
	callDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.Request(ctx, "q.never.replies.cycle", map[string]string{})
		callDone <- err
	}()
	require.Eventually(t, func() bool { return client.PendingCount() == 1 }, 3*time.Second, 5*time.Millisecond)
	client.Connection().Close() //nolint:errcheck

	select {
	case err := <-callDone:
		require.ErrorIs(t, err, rabbitmq.ErrReconnecting)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight call did not error after connection drop")
	}

	// Phase 3 — reconnectLoop redials; poll until a fresh RPC call succeeds.
	// Reconnect fires after the initial 500 ms backoff, so 10 s is generous.
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err := client.Request(ctx, q.Name, map[string]string{})
		return err == nil
	}, 10*time.Second, 500*time.Millisecond, "client did not recover within 10 s after reconnect")
}

// startEchoResponder declares a transient queue, starts a goroutine that echoes every
// request back, and returns the queue name. Caller owns closing conn and ch.
func startEchoResponder(t testing.TB) (queueName string, conn *amqp.Connection, ch *amqp.Channel) {
	t.Helper()
	var err error
	conn, err = amqp.Dial(amqpURL)
	require.NoError(t, err)
	ch, err = conn.Channel()
	require.NoError(t, err)

	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	go func() {
		for d := range msgs {
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					Body:          d.Body,
				})
		}
	}()
	return q.Name, conn, ch
}

// percentile returns the q-quantile (0 < q < 1) of durations.
func percentile(durations []time.Duration, q float64) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(durations))
	copy(sorted, durations)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)) * q)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// TestRPCClient_ConcurrentP95 asserts that the tail latency under 10-goroutine concurrency is
// no worse than 5x the sequential tail (generous bound: it catches gross regressions like a
// serialising lock held for the full round-trip). The tail is the p95 of 500 sequential and
// 2000 concurrent samples after a warm-up, so a single scheduler or GC stall on a shared host
// (one sample, or a handful) cannot move it: a p99 of 100 samples was effectively the maximum.
//
// A stall that lasts a whole phase (a loaded host) can still skew one measurement, so the
// measurement is repeated up to maxAttempts times and the test passes as soon as one attempt is
// within the bound. A serialising lock exceeds it on every attempt (a global mutex around the
// round-trip gave about 9x against the 5x bound), so it still fails; load noise has to strike
// all attempts to fail the test. This is a coarse latency-regression guard only; whether the
// round-trip is serialised at all (including partially) is decided deterministically by
// TestRPCClient_RequestsAreNotSerialised.
func TestRPCClient_ConcurrentP95(t *testing.T) {
	const (
		warmupN     = 100
		sequentialN = 500
		concurrency = 10
		perWorker   = 200
		tail        = 0.95
		factor      = 5 // concurrent tail must be <= factor x sequential tail
		maxAttempts = 3
	)

	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	qName, conn, ch := startEchoResponder(t)
	defer func() { _ = conn.Close(); _ = ch.Close() }()

	payload := map[string]string{"bench": "data"}
	request := func() time.Duration {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, err := client.Request(ctx, qName, payload)
		d := time.Since(start)
		require.NoError(t, err)
		return d
	}

	// Warm-up: connection, channel and goroutine-pool start-up costs stay out of the samples.
	for i := 0; i < warmupN; i++ {
		request()
	}

	measure := func() (tailSeq, tailConc time.Duration) {
		seqLatencies := make([]time.Duration, 0, sequentialN)
		for i := 0; i < sequentialN; i++ {
			seqLatencies = append(seqLatencies, request())
		}
		concLatencies := make([]time.Duration, concurrency*perWorker)
		var wg sync.WaitGroup
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					concLatencies[w*perWorker+i] = request()
				}
			}()
		}
		wg.Wait()
		return percentile(seqLatencies, tail), percentile(concLatencies, tail)
	}

	var tailSeq, tailConc time.Duration
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		tailSeq, tailConc = measure()
		t.Logf("attempt %d: p95 sequential=%v  p95 concurrent(10x%d)=%v  ratio=%.1fx",
			attempt, tailSeq, perWorker, tailConc, float64(tailConc)/float64(tailSeq))
		if tailConc <= time.Duration(factor)*tailSeq {
			return
		}
	}
	assert.LessOrEqual(t, tailConc, time.Duration(factor)*tailSeq,
		"p95 concurrent latency exceeded %dx the sequential baseline in all %d attempts", factor, maxAttempts)
}

// TestRPCClient_RequestsAreNotSerialised is the deterministic counterpart of the timing check
// in TestRPCClient_ConcurrentP95. The responder holds every request it receives until all
// `concurrency` of them are in flight at once, then answers them together. Requests can only
// all be in flight if nothing in the client serialises the round-trip, whole or in part: a
// global mutex, a semaphore narrower than `concurrency`, or a lock taken by only some requests
// leaves fewer than `concurrency` arrivals at the responder, the barrier never opens and the
// requests time out. No timing ratio is involved, so load on the host cannot flip the verdict.
func TestRPCClient_RequestsAreNotSerialised(t *testing.T) {
	const concurrency = 10

	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	ch, err := conn.Channel()
	require.NoError(t, err)
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	var maxInFlight atomic.Int32
	responderDone := make(chan struct{})
	// Closing the channel closes msgs, which ends the responder loop. Wait for it to exit before
	// returning so the goroutine never uses ch after the test (including on failure paths, where
	// the deferred cleanup runs while the responder may still be publishing).
	defer func() {
		_ = ch.Close()
		_ = conn.Close()
		<-responderDone
	}()
	go func() {
		defer close(responderDone)
		var held []amqp.Delivery
		for d := range msgs {
			held = append(held, d)
			if n := int32(len(held)); n > maxInFlight.Load() {
				maxInFlight.Store(n)
			}
			if len(held) < concurrency {
				continue
			}
			for _, h := range held {
				_ = ch.PublishWithContext(context.Background(), "", h.ReplyTo, false, false,
					amqp.Publishing{ContentType: "application/json", CorrelationId: h.CorrelationId, Body: h.Body})
			}
			held = nil
		}
	}()

	var wg sync.WaitGroup
	errs := make([]error, concurrency)
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, errs[w] = client.Request(ctx, q.Name, map[string]int{"worker": w})
		}()
	}
	wg.Wait()

	for w, err := range errs {
		assert.NoError(t, err, "request %d did not complete: the round-trip is serialised", w)
	}
	assert.EqualValues(t, concurrency, maxInFlight.Load(), "all requests must be in flight together")
}

// BenchmarkRPCClient_Sequential measures single-goroutine RPC round-trip throughput.
// Run with: go test -bench=BenchmarkRPCClient -benchtime=5s ./rabbitmq/...
func BenchmarkRPCClient_Sequential(b *testing.B) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(b, err)
	defer func() { _ = client.Close() }()

	qName, conn, ch := startEchoResponder(b)
	defer func() { _ = conn.Close(); _ = ch.Close() }()

	payload := map[string]string{"bench": "data"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = client.Request(ctx, qName, payload)
		cancel()
	}
}

// BenchmarkRPCClient_Concurrent10 measures throughput with 10 concurrent goroutines.
// Run with: go test -bench=BenchmarkRPCClient -benchtime=5s -cpu=1 ./rabbitmq/...
func BenchmarkRPCClient_Concurrent10(b *testing.B) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(b, err)
	defer func() { _ = client.Close() }()

	qName, conn, ch := startEchoResponder(b)
	defer func() { _ = conn.Close(); _ = ch.Close() }()

	payload := map[string]string{"bench": "data"}
	b.SetParallelism(10)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = client.Request(ctx, qName, payload)
			cancel()
		}
	})
}
