package worker_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
)

type MockRabbitMQPublisher struct {
	mock.Mock
}

func (m *MockRabbitMQPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	args := m.Called(ctx, exchange, routingKey, body)
	return args.Error(0)
}

func (m *MockRabbitMQPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	args := m.Called(ctx, queueName, correlationID, body)
	return args.Error(0)
}

func (m *MockRabbitMQPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	args := m.Called(name, durable, autoDelete, internal, noWait)
	return args.Error(0)
}

func (m *MockRabbitMQPublisher) Close() error {
	args := m.Called()
	return args.Error(0)
}

func TestOutboxWorker_ProcessEvent(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	rabbitPub := publisher.NewRabbitMQPublisher(mockPub, "test_exchange")

	w := worker.NewOutboxWorker(sharedDB, rabbitPub)

	ctx := context.Background()

	// Add an event to DB
	headers := map[string]string{"user": "test-user"}
	headersBytes, _ := json.Marshal(headers)
	event := &repository.OutboxEventModel{
		RoutingKey: "test.key",
		Payload:    json.RawMessage(`{"hello":"world"}`),
		Headers:    headersBytes,
		Status:     repository.StatusPending,
	}
	sharedDB.Create(event)

	// Expect Publish to be called
	mockPub.On("Publish", mock.Anything, "test_exchange", "test.key", mock.Anything).Return(nil).Once()

	// Process batch (which will fetch the event and process it)
	// We need to call processBatch, but it's private.
	// We can use reflection or test it by calling Start with a timeout, or we can just make it public. Let's start context and cancel it.

	ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	runWorkerFor(ctxTimeout, w, 1500*time.Millisecond)

	// Check DB status
	var updatedEvent repository.OutboxEventModel
	sharedDB.First(&updatedEvent, "id = ?", event.ID)

	assert.Equal(t, repository.StatusPublished, updatedEvent.Status)
	assert.NotNil(t, updatedEvent.ProcessedAt)
	mockPub.AssertExpectations(t)
}

func TestOutboxWorker_ProcessEvent_Errors(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	rabbitPub := publisher.NewRabbitMQPublisher(mockPub, "test_exchange")

	w := worker.NewOutboxWorker(sharedDB, rabbitPub)

	ctx := context.Background()

	// 1. Invalid Headers
	eventInvalidHeaders := &repository.OutboxEventModel{
		RoutingKey: "test.invalid.headers",
		Payload:    json.RawMessage(`{}`),
		Headers:    []byte(`"invalid string json"`),
		Status:     repository.StatusPending,
	}
	sharedDB.Create(eventInvalidHeaders)
	mockPub.On("Publish", mock.Anything, "test_exchange", "test.invalid.headers", mock.Anything).Return(nil).Once()

	// 2. Publish fails
	eventPublishFail := &repository.OutboxEventModel{
		RoutingKey: "test.publish.fail",
		Payload:    json.RawMessage(`{}`),
		Status:     repository.StatusPending,
	}
	sharedDB.Create(eventPublishFail)
	mockPub.On("Publish", mock.Anything, "test_exchange", "test.publish.fail", mock.Anything).Return(assert.AnError).Once()

	// Process batch via Start
	ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	runWorkerFor(ctxTimeout, w, 1500*time.Millisecond)

	var invalidHdrEvent repository.OutboxEventModel
	sharedDB.First(&invalidHdrEvent, "id = ?", eventInvalidHeaders.ID)
	assert.Equal(t, repository.StatusPublished, invalidHdrEvent.Status)

	var failEvent repository.OutboxEventModel
	sharedDB.First(&failEvent, "id = ?", eventPublishFail.ID)
	assert.Equal(t, repository.StatusFailed, failEvent.Status)
	assert.Equal(t, 1, failEvent.Attempts)
	assert.NotNil(t, failEvent.NextAttemptAt)

	mockPub.AssertExpectations(t)
}

// runWorkerFor runs the worker, lets it poll for d, then stops it and waits until Start has
// returned so no background poller outlives the test and consumes another test's events.
func runWorkerFor(ctx context.Context, w *worker.OutboxWorker, d time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Start(ctx)
	}()
	time.Sleep(d)
	cancel()
	<-done
}
