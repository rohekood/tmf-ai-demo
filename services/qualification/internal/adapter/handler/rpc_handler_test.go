package handler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/adapter/handler"
	"tmf/services/qualification/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type MockSessionRepository struct {
	mock.Mock
}

func (m *MockSessionRepository) Create(ctx context.Context, session *domain.QualificationSession) (string, error) {
	args := m.Called(ctx, session)
	return args.String(0), args.Error(1)
}

func (m *MockSessionRepository) CreateIfAbsent(ctx context.Context, session *domain.QualificationSession) (bool, error) {
	args := m.Called(ctx, session)
	return args.Bool(0), args.Error(1)
}

func (m *MockSessionRepository) Get(ctx context.Context, sessionID string) (*domain.QualificationSession, error) {
	args := m.Called(ctx, sessionID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.QualificationSession), args.Error(1)
}

func (m *MockSessionRepository) Update(ctx context.Context, session *domain.QualificationSession) error {
	args := m.Called(ctx, session)
	return args.Error(0)
}

func (m *MockSessionRepository) Delete(ctx context.Context, sessionID string) error {
	args := m.Called(ctx, sessionID)
	return args.Error(0)
}

func (m *MockSessionRepository) FindExpired(ctx context.Context) ([]*domain.QualificationSession, error) {
	args := m.Called(ctx)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]*domain.QualificationSession), args.Error(1)
}

type MockPublisher struct {
	mock.Mock
}

func (m *MockPublisher) Publish(ctx context.Context, exchange, routingKey string, payload any) error {
	args := m.Called(ctx, exchange, routingKey, payload)
	return args.Error(0)
}

func (m *MockPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	args := m.Called(ctx, queueName, correlationID, body)
	return args.Error(0)
}

func (m *MockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	args := m.Called(name, durable, autoDelete, internal, noWait)
	return args.Error(0)
}

func (m *MockPublisher) Close() error {
	args := m.Called()
	return args.Error(0)
}

type MockConsumer struct {
	mock.Mock
}

func (m *MockConsumer) Subscribe(topic string, handler rabbitmq.ConsumerHandler) error {
	args := m.Called(topic, handler)
	return args.Error(0)
}

func (m *MockConsumer) Close() error {
	args := m.Called()
	return args.Error(0)
}

func TestRPCHandler(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	t.Run("HandleGetSession - Success", func(t *testing.T) {
		repo := new(MockSessionRepository)
		pub := new(MockPublisher)
		h := handler.NewRPCHandler(repo, pub, logger)

		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "replyQ")
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr1")

		session := &domain.QualificationSession{
			ID:        "sess-1",
			ExpiresAt: time.Now().UTC().Add(1 * time.Hour),
		}
		repo.On("Get", ctx, "sess-1").Return(session, nil)
		pub.On("PublishToQueue", ctx, "replyQ", "corr1", session).Return(nil)

		payload := []byte(`{"sessionId":"sess-1"}`)
		err := h.HandleGetSession(ctx, payload)

		assert.NoError(t, err)
		repo.AssertExpectations(t)
		pub.AssertExpectations(t)
	})

	t.Run("HandleGetSession - Expired", func(t *testing.T) {
		repo := new(MockSessionRepository)
		pub := new(MockPublisher)
		h := handler.NewRPCHandler(repo, pub, logger)

		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "replyQ")
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr1")

		session := &domain.QualificationSession{
			ID:        "sess-1",
			ExpiresAt: time.Now().UTC().Add(-1 * time.Hour),
		}
		repo.On("Get", ctx, "sess-1").Return(session, nil)
		pub.On("PublishToQueue", ctx, "replyQ", "corr1", mock.Anything).Return(nil)

		payload := []byte(`{"sessionId":"sess-1"}`)
		err := h.HandleGetSession(ctx, payload)

		assert.NoError(t, err)
		repo.AssertExpectations(t)
		pub.AssertExpectations(t)
	})

	t.Run("HandleGetSession - Not Found", func(t *testing.T) {
		repo := new(MockSessionRepository)
		pub := new(MockPublisher)
		h := handler.NewRPCHandler(repo, pub, logger)

		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "replyQ")
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr1")

		repo.On("Get", ctx, "sess-1").Return(nil, errors.New("not found"))
		pub.On("PublishToQueue", ctx, "replyQ", "corr1", mock.Anything).Return(nil)

		payload := []byte(`{"sessionId":"sess-1"}`)
		err := h.HandleGetSession(ctx, payload)

		assert.NoError(t, err)
		repo.AssertExpectations(t)
		pub.AssertExpectations(t)
	})

	t.Run("HandleGetSession - Invalid JSON", func(t *testing.T) {
		h := handler.NewRPCHandler(nil, nil, logger)
		err := h.HandleGetSession(context.Background(), []byte(`{`))
		assert.Error(t, err)
	})

	t.Run("HandleGetSession - Missing Context", func(t *testing.T) {
		repo := new(MockSessionRepository)
		h := handler.NewRPCHandler(repo, nil, logger)

		session := &domain.QualificationSession{
			ID:        "sess-1",
			ExpiresAt: time.Now().UTC().Add(1 * time.Hour),
		}
		repo.On("Get", mock.Anything, "sess-1").Return(session, nil)

		payload := []byte(`{"sessionId":"sess-1"}`)
		err := h.HandleGetSession(context.Background(), payload)
		assert.Error(t, err)
	})

	t.Run("replyError - Missing Context", func(t *testing.T) {
		repo := new(MockSessionRepository)
		h := handler.NewRPCHandler(repo, nil, logger)

		repo.On("Get", mock.Anything, "sess-1").Return(nil, errors.New("not found"))

		payload := []byte(`{"sessionId":"sess-1"}`)
		err := h.HandleGetSession(context.Background(), payload)
		assert.Error(t, err)
	})

	t.Run("BindRPCHandlers", func(t *testing.T) {
		h := handler.NewRPCHandler(nil, nil, logger)
		cons := new(MockConsumer)
		cons.On("Subscribe", "query.qual.session.get", mock.Anything).Return(nil)

		err := h.BindRPCHandlers(cons)
		assert.NoError(t, err)
	})

	t.Run("BindRPCHandlers Error", func(t *testing.T) {
		h := handler.NewRPCHandler(nil, nil, logger)
		cons := new(MockConsumer)
		cons.On("Subscribe", "query.qual.session.get", mock.Anything).Return(errors.New("sub error"))

		err := h.BindRPCHandlers(cons)
		assert.Error(t, err)
	})
}

// TestRPCHandler_ErrorRepliesAreSafe asserts the {"error"} envelope never carries
// raw repository text (SQL, hostnames) and that the raw error is logged instead.
func TestRPCHandler_ErrorRepliesAreSafe(t *testing.T) {
	cases := []struct {
		name    string
		getErr  error
		expires time.Time
		want    map[string]string
	}{
		{"not found", fmt.Errorf("%w: sess-1", domain.ErrSessionNotFound), time.Time{},
			map[string]string{"error": "session not found", "code": "NOT_FOUND"}},
		{"expired", nil, time.Now().UTC().Add(-time.Hour),
			map[string]string{"error": "session expired", "code": "NOT_FOUND"}},
		{"database failure", errors.New("failed to get session: pq: connection refused 10.0.0.9:5432"), time.Time{},
			map[string]string{"error": "internal error", "code": "INTERNAL"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			repo := new(MockSessionRepository)
			pub := new(MockPublisher)
			h := handler.NewRPCHandler(repo, pub, logger)
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "replyQ")
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-77")
			if c.getErr != nil {
				repo.On("Get", ctx, "sess-1").Return(nil, c.getErr)
			} else {
				repo.On("Get", ctx, "sess-1").Return(&domain.QualificationSession{ID: "sess-1", ExpiresAt: c.expires}, nil)
			}
			var sent any
			pub.On("PublishToQueue", ctx, "replyQ", "corr-77", mock.Anything).Run(func(a mock.Arguments) { sent = a.Get(3) }).Return(nil)

			require.NoError(t, h.HandleGetSession(ctx, []byte(`{"sessionId":"sess-1"}`)))
			assert.Equal(t, c.want, sent)
			if c.name == "database failure" {
				assert.Contains(t, logs.String(), "10.0.0.9", "raw error is logged server-side")
				assert.Contains(t, logs.String(), "corr-77")
			}
		})
	}
}
