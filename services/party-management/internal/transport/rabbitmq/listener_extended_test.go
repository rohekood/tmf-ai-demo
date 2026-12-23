package rabbitmq

import (
	"context"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"tmf/services/party-management/internal/domain"
)

func TestNewListener(t *testing.T) {
	_, err := NewListener(nil, false)
	assert.NoError(t, err)

	l, err := NewListener(&amqp.Connection{}, false)
	assert.NoError(t, err)
	assert.NotNil(t, l)
}

// TestListener_Start_ChannelError checks that Start reports a connection that
// can no longer open channels (here: already closed) instead of panicking.
func TestListener_Start_ChannelError(t *testing.T) {
	topologyBroker(t)
	conn, err := amqp.Dial(topoURL)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	l, err := NewListener(conn, false)
	require.NoError(t, err)

	err = l.Start(context.Background(), &Handlers{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to open channel")
	assert.ErrorIs(t, err, amqp.ErrClosed)
}

// TestListener_GetHandler_FinalizeCancelKeys ensures finalize and cancel
// routing keys are mapped correctly (they were not in listener_test.go).
func TestListener_GetHandler_FinalizeCancelKeys(t *testing.T) {
	l := &Listener{}
	h := &Handlers{}

	handler, valid := l.GetHandler(CmdPartyFinalizeDeletion, h)
	assert.True(t, valid)
	assert.NotNil(t, handler)

	handler, valid = l.GetHandler(CmdPartyCancelDeletion, h)
	assert.True(t, valid)
	assert.NotNil(t, handler)
}

// TestListener_Start_WithRealRabbitMQ starts the listener using the shared
// testcontainers connection and immediately cancels the context to exercise the
// ctx.Done() branch in the main message loop.
func TestListener_Start_WithRealRabbitMQ(t *testing.T) {
	if sharedConn == nil {
		t.Skip("Skipping integration test: testcontainers unavailable")
	}

	l, err := NewListener(sharedConn, false)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	err = l.Start(ctx, &Handlers{})
	assert.NoError(t, err)
}

func TestListener_MessageProcessing(t *testing.T) {
	if sharedConn == nil {
		t.Skip("Skipping integration test: testcontainers unavailable")
	}

	mockRepo := new(MockRepository)
	mockRepo.On("CreateIndividual", testifymock.Anything, testifymock.Anything).Return(nil)
	mockRepo.On("GetIndividual", testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound).Maybe()
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	l, err := NewListener(sharedConn, false)
	require.NoError(t, err)

	ctx := t.Context()

	// Start listener in a goroutine
	go func() {
		_ = l.Start(ctx, h)
	}()

	// Wait until the listener consumes both queues (exchanges and queues are bound).
	waitConsuming(t, PartyQueue, "party.events")

	ch, err := sharedConn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	// Direct reply-to requires a consumer (auto-ack) on the same channel before a message
	// naming it is published; without one the broker closes the channel (406) and later
	// publishes fail intermittently.
	replies, err := ch.Consume("amq.rabbitmq.reply-to", "", true, false, false, false, nil)
	require.NoError(t, err)

	// Setup valid user header for AuthMiddleware
	authHeaders := amqp.Table{
		"user": "{\"id\":\"test-user\",\"roles\":[\"admin\"]}",
	}

	// 1. Publish Valid Command (Covers success branch)
	err = ch.PublishWithContext(ctx, CommandExchange, CmdPartyCreate, false, false, amqp.Publishing{
		ContentType: "application/json",
		Headers:     authHeaders,
		Body:        []byte(`{"@type":"Individual","id":"msg-test"}`),
	})
	assert.NoError(t, err)

	// 2. Publish Invalid Command with ReplyTo (Covers error + reply branch)
	err = ch.PublishWithContext(ctx, CommandExchange, CmdPartyCreate, false, false, amqp.Publishing{
		ContentType:   "application/json",
		ReplyTo:       "amq.rabbitmq.reply-to",
		CorrelationId: "1234",
		Body:          []byte(`{bad-json}`),
	})
	assert.NoError(t, err)
	select {
	case reply := <-replies:
		assert.Equal(t, "1234", reply.CorrelationId)
	case <-time.After(5 * time.Second):
		t.Fatal("no error reply received on amq.rabbitmq.reply-to")
	}

	// 3. Publish Unknown Routing Key Command (Covers nack branch)
	err = ch.PublishWithContext(ctx, CommandExchange, "unknown.command", false, false, amqp.Publishing{
		ContentType: "application/json",
		Body:        []byte(`{}`),
	})
	assert.NoError(t, err)

	// 4. Publish Valid Event (Covers success event branch)
	err = ch.PublishWithContext(ctx, EventExchange, EvtCustomerCreated, false, false, amqp.Publishing{
		ContentType: "application/json",
		Body:        []byte(`{"id":"evt-1"}`),
	})
	assert.NoError(t, err)

	// 5. Publish Unknown Event (Covers log branch)
	err = ch.PublishWithContext(ctx, EventExchange, "unknown.event", false, false, amqp.Publishing{
		Body: []byte(`{}`),
	})
	assert.NoError(t, err)

	// Wait for processing to complete: every delivery was handled (the queues hold nothing
	// ready or unacknowledged).
	waitQueuesDrained(t, PartyQueue, "party.events")
}
