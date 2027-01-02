package rabbitmq

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRPCHandler_HandleGetCustomer(t *testing.T) {
	mockRepo := new(MockRepository)
	mockPub := new(MockPublisher)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	h := NewRPCHandler(mockRepo, mockPub, logger)
	ctx := context.Background()

	// Setup Context with ReplyTo/CorrelationID
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply-queue")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")

	// Case 1: Success
	reqPayload := `{"customerId": "cust-1"}`
	cust := &domain.Customer{
		ID:        "cust-1",
		Status:    domain.CustomerStatusActive,
		PartyType: "Organization",
		Characteristics: []domain.CustomerCharacteristic{
			{Name: "tier", Value: "Gold"},
		},
		MarketSegments: []domain.MarketSegment{
			{Name: "Consumer"},
		},
	}

	mockRepo.On("GetCustomer", mock.Anything, "cust-1").Return(cust, nil).Once()
	mockPub.On("PublishToQueue", mock.Anything, "reply-queue", "corr-1", mock.MatchedBy(func(resp map[string]any) bool {
		return resp["id"] == "cust-1" &&
			resp["tier"] == "Gold" &&
			resp["segment"] == "Consumer" &&
			resp["partyType"] == "Organization" &&
			resp["status"] == domain.CustomerStatusActive
	})).Return(nil).Once()

	err := h.HandleGetCustomer(ctx, []byte(reqPayload))
	assert.NoError(t, err)

	// Case 2: Customer Not Found
	mockRepo.On("GetCustomer", mock.Anything, "missing").Return(nil, domain.ErrNotFound).Once()
	mockPub.On("PublishToQueue", mock.Anything, "reply-queue", "corr-1", mock.MatchedBy(func(resp map[string]string) bool {
		return resp["error"] == "customer not found" && resp["code"] == CodeNotFound
	})).Return(nil).Once()

	reqPayloadMissing := `{"customerId": "missing"}`
	err = h.HandleGetCustomer(ctx, []byte(reqPayloadMissing))
	assert.NoError(t, err) // Should handle error gracefully by replying

	mockRepo.AssertExpectations(t)
	mockPub.AssertExpectations(t)
}

func TestRPCHandler_ExtractHelpers(t *testing.T) {
	// Test extractTier
	c1 := &domain.Customer{Characteristics: []domain.CustomerCharacteristic{{Name: "tier", Value: "Platinum"}}}
	assert.Equal(t, "Platinum", extractTier(c1))

	c2 := &domain.Customer{}
	assert.Equal(t, "Standard", extractTier(c2)) // Default

	// Test extractSegment
	c3 := &domain.Customer{MarketSegments: []domain.MarketSegment{{Name: "B2B"}}}
	assert.Equal(t, "B2B", extractSegment(c3))

	c4 := &domain.Customer{}
	assert.Equal(t, "Residential", extractSegment(c4)) // Default
}

type MockConsumer struct {
	mock.Mock
}

func (m *MockConsumer) Subscribe(routingKey string, handler rabbitmq.ConsumerHandler) error {
	args := m.Called(routingKey, handler)
	return args.Error(0)
}

func (m *MockConsumer) Start(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

func (m *MockConsumer) Close() error {
	args := m.Called()
	return args.Error(0)
}

func TestRPCHandler_BindRPCHandlers(t *testing.T) {
	mockRepo := new(MockRepository)
	mockPub := new(MockPublisher)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	h := NewRPCHandler(mockRepo, mockPub, logger)

	mockConsumer := new(MockConsumer)
	mockConsumer.On("Subscribe", "query.customer.get", mock.Anything).Return(errors.New("sub error")).Once()
	err := h.BindRPCHandlers(mockConsumer)
	assert.Error(t, err)

	mockConsumer2 := new(MockConsumer)
	mockConsumer2.On("Subscribe", "query.customer.get", mock.Anything).Return(nil)
	err = h.BindRPCHandlers(mockConsumer2)
	assert.NoError(t, err)

	mockConsumer.AssertExpectations(t)
}

func TestRPCHandler_HandleGetCustomer_BadRequests(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	replyCtx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q"),
		rabbitmq.ContextKeyAMQPCorrelationID, "corr")

	t.Run("malformed JSON", func(t *testing.T) {
		h := NewRPCHandler(new(MockRepository), new(MockPublisher), logger)
		err := h.HandleGetCustomer(replyCtx, []byte(`{nope`))
		assert.ErrorContains(t, err, "failed to unmarshal request")
		assert.True(t, rabbitmq.IsPermanent(err), "malformed JSON is dead-lettered, not retried")
	})
	t.Run("found customer but no reply destination in context", func(t *testing.T) {
		repo := new(MockRepository)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil)
		h := NewRPCHandler(repo, new(MockPublisher), logger)
		err := h.HandleGetCustomer(context.Background(), []byte(`{"customerId":"c-1"}`))
		assert.ErrorContains(t, err, "missing replyTo or correlationId")
		assert.True(t, rabbitmq.IsPermanent(err), "an unanswerable request is dead-lettered, not retried")
	})
	t.Run("lookup error but no reply destination in context", func(t *testing.T) {
		repo := new(MockRepository)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(nil, errors.New("not found"))
		h := NewRPCHandler(repo, new(MockPublisher), logger)
		err := h.HandleGetCustomer(context.Background(), []byte(`{"customerId":"c-1"}`))
		assert.ErrorContains(t, err, "missing replyTo or correlationId")
		assert.True(t, rabbitmq.IsPermanent(err), "an unanswerable request is dead-lettered, not retried")
	})
}

func TestRPCHandler_HandleGetCustomer_PublishFailureStaysRetryable(t *testing.T) {
	repo := new(MockRepository)
	repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil)
	pub := new(MockPublisher)
	pub.On("PublishToQueue", mock.Anything, "q", "corr", mock.Anything).Return(errors.New("publisher reconnecting"))
	h := NewRPCHandler(repo, pub, slog.New(slog.NewTextHandler(os.Stdout, nil)))
	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q"),
		rabbitmq.ContextKeyAMQPCorrelationID, "corr")

	err := h.HandleGetCustomer(ctx, []byte(`{"customerId":"c-1"}`))

	assert.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a failed reply publish is transient")
}

func TestRPCHandler_HandleGetCustomer_EmailOnlyWhenAskedFor(t *testing.T) {
	logs := new(bytes.Buffer)
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q"),
		rabbitmq.ContextKeyAMQPCorrelationID, "corr")
	past := time.Now().Add(-time.Hour)
	cust := &domain.Customer{ID: "c-1", ContactMediums: []domain.ContactMedium{
		{MediumType: "Phone", Value: "+49 30 1", Preferred: true, ValidForStart: past},
		{MediumType: "Email", Value: "old@example.test", ValidForStart: past, CreatedAt: past},
		{MediumType: "email", Value: " main@example.test ", Preferred: true, ValidForStart: past, CreatedAt: past.Add(time.Minute)},
	}}

	for name, tc := range map[string]struct {
		payload string
		wantKey bool
		want    string
	}{
		"not asked":   {`{"customerId":"c-1"}`, false, ""},
		"asked":       {`{"customerId":"c-1","contact":"email","contactToken":"s3cret-token"}`, true, "main@example.test"},
		"other kinds": {`{"customerId":"c-1","contact":"phone","contactToken":"s3cret-token"}`, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo, pub := new(MockRepository), new(MockPublisher)
			repo.On("GetCustomer", mock.Anything, "c-1").Return(cust, nil)
			pub.On("PublishToQueue", mock.Anything, "q", "corr", mock.MatchedBy(func(resp map[string]any) bool {
				email, has := resp["email"]
				return has == tc.wantKey && (!has || email == tc.want)
			})).Return(nil).Once()
			require.NoError(t, NewRPCHandler(repo, pub, logger, WithContactToken("s3cret-token")).HandleGetCustomer(ctx, []byte(tc.payload)))
			pub.AssertExpectations(t)
		})
	}
	assert.NotContains(t, logs.String(), "example.test", "the address is never logged")
}

func TestEmailOf(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	med := func(typ, v string, preferred bool, start time.Time, end *time.Time, created time.Time) domain.ContactMedium {
		return domain.ContactMedium{MediumType: typ, Value: v, Preferred: preferred, ValidForStart: start, ValidForEnd: end, CreatedAt: created}
	}
	tests := []struct {
		name string
		in   []domain.ContactMedium
		want string
	}{
		{"none", nil, ""},
		{"phone only", []domain.ContactMedium{med("Phone", "1", true, past, nil, past)}, ""},
		{"blank value", []domain.ContactMedium{med("Email", "  ", true, past, nil, past)}, ""},
		{"not yet valid", []domain.ContactMedium{med("Email", "a@x.test", true, future, nil, past)}, ""},
		{"expired", []domain.ContactMedium{med("Email", "a@x.test", true, past, &past, past)}, ""},
		{"valid until later", []domain.ContactMedium{med("Email", "a@x.test", false, past, &future, past)}, "a@x.test"},
		{"preferred wins over earlier", []domain.ContactMedium{
			med("Email", "first@x.test", false, past, nil, past.Add(-time.Hour)),
			med("Email", "pref@x.test", true, past, nil, past)}, "pref@x.test"},
		{"earliest of equals", []domain.ContactMedium{
			med("Email", "later@x.test", false, past, nil, past.Add(time.Minute)),
			med("Email", "early@x.test", false, past, nil, past)}, "early@x.test"},
		{"a later preferred does not lose to an earlier preferred", []domain.ContactMedium{
			med("Email", "p1@x.test", true, past, nil, past),
			med("Email", "p2@x.test", true, past, nil, past.Add(time.Minute))}, "p1@x.test"},
		{"an unpreferred never beats a preferred", []domain.ContactMedium{
			med("Email", "pref@x.test", true, past, nil, past.Add(time.Minute)),
			med("Email", "plain@x.test", false, past, nil, past)}, "pref@x.test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, emailOf(&domain.Customer{ContactMediums: tt.in}, now))
		})
	}
}

// Who may ask for contact=email: the broker has one user with full rights and the query carries no
// authenticated caller, so the asker proves itself with the shared contact token. Anyone else gets
// a FORBIDDEN reply that holds no address (and no other customer data, not even whether the
// customer exists), and the customer is not even read.
func TestRPCHandler_HandleGetCustomer_AnUnauthorisedAskerGetsNoAddress(t *testing.T) {
	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q"),
		rabbitmq.ContextKeyAMQPCorrelationID, "corr")
	for name, tc := range map[string]struct {
		configured string
		payload    string
	}{
		"no token presented":           {"s3cret-token", `{"customerId":"c-1","contact":"email"}`},
		"a wrong token":                {"s3cret-token", `{"customerId":"c-1","contact":"email","contactToken":"guess"}`},
		"a prefix of the token":        {"s3cret-token", `{"customerId":"c-1","contact":"email","contactToken":"s3cret"}`},
		"nothing configured, none":     {"", `{"customerId":"c-1","contact":"email"}`},
		"nothing configured, an empty": {"", `{"customerId":"c-1","contact":"email","contactToken":""}`},
		"nothing configured, a guess":  {"", `{"customerId":"c-1","contact":"email","contactToken":"guess"}`},
		"another kind of contact":      {"s3cret-token", `{"customerId":"c-1","contact":"phone"}`},
	} {
		t.Run(name, func(t *testing.T) {
			logs := new(bytes.Buffer)
			repo, pub := new(MockRepository), new(MockPublisher)
			pub.On("PublishToQueue", mock.Anything, "q", "corr", mock.MatchedBy(func(resp map[string]string) bool {
				_, leaked := resp["email"]
				return !leaked && len(resp) == 2 && resp["code"] == CodeForbidden && resp["error"] == "contact query not permitted"
			})).Return(nil).Once()

			h := NewRPCHandler(repo, pub, slog.New(slog.NewJSONHandler(logs, nil)), WithContactToken(tc.configured))
			require.NoError(t, h.HandleGetCustomer(ctx, []byte(tc.payload)))

			pub.AssertExpectations(t)
			repo.AssertNotCalled(t, "GetCustomer", mock.Anything, mock.Anything)
			assert.Contains(t, logs.String(), "Contact query refused")
			assert.NotContains(t, logs.String(), "guess", "a presented token is never logged")
		})
	}
}

func TestRPCHandler_HandleGetCustomer_AForbiddenReplyWithoutAReplyDestinationIsPermanent(t *testing.T) {
	h := NewRPCHandler(new(MockRepository), new(MockPublisher), slog.New(slog.NewTextHandler(os.Stdout, nil)))
	err := h.HandleGetCustomer(context.Background(), []byte(`{"customerId":"c-1","contact":"email"}`))
	assert.True(t, rabbitmq.IsPermanent(err))
}
