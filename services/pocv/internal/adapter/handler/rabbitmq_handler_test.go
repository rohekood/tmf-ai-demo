package handler

import (
	"context"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

type mockSagaUseCase struct {
	startSaga               func(ctx context.Context, cartID, sagaID string) error
	handleInventoryReserved func(ctx context.Context, sagaID string) error
	handleInventoryFailed   func(ctx context.Context, sagaID string) error
	handlePaymentAuthorized func(ctx context.Context, sagaID string) error
	handlePaymentDeclined   func(ctx context.Context, sagaID string) error
	handleInventoryReleased func(ctx context.Context, sagaID string) error
	handleOrderCreated      func(ctx context.Context, sagaID, orderID string) error
	getSaga                 func(ctx context.Context, id string) (*domain.SagaInstance, error)
}

func (m *mockSagaUseCase) StartSaga(ctx context.Context, cartID, sagaID string) error {
	if m.startSaga != nil {
		return m.startSaga(ctx, cartID, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandleInventoryReserved(ctx context.Context, sagaID string) error {
	if m.handleInventoryReserved != nil {
		return m.handleInventoryReserved(ctx, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandleInventoryFailed(ctx context.Context, sagaID string) error {
	if m.handleInventoryFailed != nil {
		return m.handleInventoryFailed(ctx, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandlePaymentAuthorized(ctx context.Context, sagaID string) error {
	if m.handlePaymentAuthorized != nil {
		return m.handlePaymentAuthorized(ctx, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandlePaymentDeclined(ctx context.Context, sagaID string) error {
	if m.handlePaymentDeclined != nil {
		return m.handlePaymentDeclined(ctx, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandleInventoryReleased(ctx context.Context, sagaID string) error {
	if m.handleInventoryReleased != nil {
		return m.handleInventoryReleased(ctx, sagaID)
	}
	return nil
}

func (m *mockSagaUseCase) HandleOrderCreated(ctx context.Context, sagaID, orderID string) error {
	if m.handleOrderCreated != nil {
		return m.handleOrderCreated(ctx, sagaID, orderID)
	}
	return nil
}

func (m *mockSagaUseCase) GetSaga(ctx context.Context, id string) (*domain.SagaInstance, error) {
	if m.getSaga != nil {
		return m.getSaga(ctx, id)
	}
	return nil, nil
}

func TestHandleSagaEvent(t *testing.T) {
	uc := &mockSagaUseCase{}
	h := NewRabbitMQHandler(uc, &mockPublisher{})

	tests := []struct {
		name       string
		routingKey string
		payload    []byte
	}{
		{"OrderCheckoutSubmit", rabbitmq.CmdOrderCheckoutSubmit, []byte(`{"cartId": "c1"}`)},
		{"InventoryReserved", rabbitmq.EvtInventoryResourceReserved, []byte(`{"orderId": "o1"}`)},
		{"InventoryFailed", rabbitmq.EvtInventoryResourceFailed, []byte(`{"orderId": "o1"}`)},
		{"InventoryReleased", rabbitmq.EvtInventoryResourceReleased, []byte(`{"sagaId": "s1"}`)},
		{"PaymentAuthorized", rabbitmq.EvtPaymentTransactionAuthorized, []byte(`{"sagaId": "s1"}`)},
		{"PaymentDeclined", rabbitmq.EvtPaymentTransactionDeclined, []byte(`{"sagaId": "s1"}`)},
		{"OrderCreated", rabbitmq.EvtOrderManagementCreated, []byte(`{"sagaId": "s1", "orderId": "o1"}`)},
		{"Unknown", "unknown.key", []byte(`{}`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, tt.routingKey)
			err := h.HandleSagaEvent(ctx, tt.payload)
			if err != nil {
				t.Errorf("HandleSagaEvent() unexpected error: %v", err)
			}
		})
	}
}

func TestHandleSubmitOrder(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
	}{
		{"Success", []byte(`{"cartId": "c1"}`), nil, false},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"}`), nil, false},
		{"UnmarshalError", []byte(`invalid`), nil, false}, // Returns nil on unmarshal err
		{"MalformedSagaIdDropped", []byte(`{"cartId": "c1", "sagaId": "not-a-uuid"}`), errors.New("must not be called"), false},
		{"UseCaseError", []byte(`{"cartId": "c1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				startSaga: func(ctx context.Context, cartID, sagaID string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleSubmitOrder(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleSubmitOrder() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryReserved(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
	}{
		{"Success", []byte(`{"orderId": "o1"}`), nil, false},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "s1"}`), nil, false},
		{"UnmarshalError", []byte(`invalid`), nil, false},
		{"UseCaseError", []byte(`{"orderId": "o1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				handleInventoryReserved: func(ctx context.Context, sagaID string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleInventoryReserved(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryReserved() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryFailed(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
	}{
		{"Success", []byte(`{"orderId": "o1"}`), nil, false},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "s1"}`), nil, false},
		{"UnmarshalError", []byte(`invalid`), nil, false},
		{"UseCaseError", []byte(`{"orderId": "o1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				handleInventoryFailed: func(ctx context.Context, sagaID string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleInventoryFailed(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryFailed() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandlePaymentAuthorized(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
	}{
		{"Success", []byte(`{"sagaId": "s1"}`), nil, false},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "s1"}`), nil, false},
		{"UnmarshalError", []byte(`invalid`), nil, false},
		{"UseCaseError", []byte(`{"sagaId": "s1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				handlePaymentAuthorized: func(ctx context.Context, sagaID string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandlePaymentAuthorized(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandlePaymentAuthorized() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandlePaymentDeclined(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
	}{
		{"Success", []byte(`{"sagaId": "s1"}`), nil, false},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "s1"}`), nil, false},
		{"UnmarshalError", []byte(`invalid`), nil, false},
		{"UseCaseError", []byte(`{"sagaId": "s1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				handlePaymentDeclined: func(ctx context.Context, sagaID string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandlePaymentDeclined(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandlePaymentDeclined() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryReleased(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		wantSagaID  string
		wantCalled  bool
		expectError bool
	}{
		{"Success", []byte(`{"sagaId": "s1"}`), nil, "s1", true, false},
		{"UnmarshalError", []byte(`invalid`), nil, "", false, false},
		{"UseCaseError", []byte(`{"sagaId": "s1"}`), errors.New("err"), "s1", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotID string
			called := false
			uc := &mockSagaUseCase{
				handleInventoryReleased: func(ctx context.Context, sagaID string) error {
					called, gotID = true, sagaID
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleInventoryReleased(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryReleased() error = %v, expectError %v", err, tt.expectError)
			}
			if called != tt.wantCalled || gotID != tt.wantSagaID {
				t.Errorf("called=%v sagaID=%q, want %v %q", called, gotID, tt.wantCalled, tt.wantSagaID)
			}
		})
	}
}

func TestHandleOrderCreated(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	const orderID = "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	tests := []struct {
		name        string
		payload     string
		mockErr     error
		wantCalled  bool
		expectError bool
	}{
		{"Success", `{"sagaId": "` + sagaID + `", "orderId": "` + orderID + `"}`, nil, true, false},
		{"UnmarshalError", `invalid`, nil, false, false},
		{"MissingSagaId", `{"orderId": "` + orderID + `"}`, nil, false, false},
		{"MissingOrderId", `{"sagaId": "` + sagaID + `"}`, nil, false, false},
		{"MalformedOrderId", `{"sagaId": "` + sagaID + `", "orderId": "o1"}`, nil, false, false},
		{"UseCaseError", `{"sagaId": "` + sagaID + `", "orderId": "` + orderID + `"}`, errors.New("err"), true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var called bool
			var gotSaga, gotOrder string
			uc := &mockSagaUseCase{
				handleOrderCreated: func(ctx context.Context, s, o string) error {
					called, gotSaga, gotOrder = true, s, o
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleOrderCreated(context.Background(), []byte(tt.payload))
			if (err != nil) != tt.expectError {
				t.Errorf("HandleOrderCreated() error = %v, expectError %v", err, tt.expectError)
			}
			if called != tt.wantCalled {
				t.Fatalf("use case called = %v, want %v", called, tt.wantCalled)
			}
			if called && (gotSaga != sagaID || gotOrder != orderID) {
				t.Errorf("use case got saga %q order %q", gotSaga, gotOrder)
			}
		})
	}
}

type mockPublisher struct {
	publishToQueue func(ctx context.Context, queueName, correlationID string, body any) error
}

func (m *mockPublisher) PublishToQueue(ctx context.Context, queueName, correlationID string, body any) error {
	if m.publishToQueue != nil {
		return m.publishToQueue(ctx, queueName, correlationID, body)
	}
	return nil
}

func (m *mockPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	return nil
}
func (m *mockPublisher) PublishToTopic(ctx context.Context, routingKey string, body any) error {
	return nil
}
func (m *mockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	return nil
}
func (m *mockPublisher) Close() error { return nil }
