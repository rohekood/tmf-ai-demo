package handler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

type mockSagaUseCase struct {
	startSaga               func(ctx context.Context, cartID, sagaID, token string) error
	handleInventoryReserved func(ctx context.Context, sagaID string) error
	handleInventoryFailed   func(ctx context.Context, sagaID string) error
	handlePaymentAuthorized func(ctx context.Context, sagaID string) error
	handlePaymentDeclined   func(ctx context.Context, sagaID, reason string) error
	handleInventoryReleased func(ctx context.Context, sagaID string) error
	handleOrderCreated      func(ctx context.Context, sagaID, orderID string) error
	startReferredSaga       func(ctx context.Context, cartID, sagaID, token string, ref domain.CreditReferral) error
	handleOrderHeld         func(ctx context.Context, sagaID, orderID string) error
	handleOrderReviewed     func(ctx context.Context, sagaID, orderID, decision, result, reason string) error
	getSaga                 func(ctx context.Context, id string) (*domain.SagaInstance, error)
	startSagaFromQuote      func(ctx context.Context, q domain.AcceptedQuote) error
	quoteHandover           domain.QuoteHandover // reported when startSagaFromQuote succeeds
}

func (m *mockSagaUseCase) StartSagaFromQuote(ctx context.Context, q domain.AcceptedQuote) (domain.QuoteHandover, error) {
	if m.startSagaFromQuote != nil {
		if err := m.startSagaFromQuote(ctx, q); err != nil {
			return domain.QuoteHandover{}, err
		}
	}
	return m.quoteHandover, nil
}

func (m *mockSagaUseCase) StartSaga(ctx context.Context, cartID, sagaID, token string) error {
	if m.startSaga != nil {
		return m.startSaga(ctx, cartID, sagaID, token)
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

func (m *mockSagaUseCase) HandlePaymentDeclined(ctx context.Context, sagaID, reason string) error {
	if m.handlePaymentDeclined != nil {
		return m.handlePaymentDeclined(ctx, sagaID, reason)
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

func (m *mockSagaUseCase) StartReferredSaga(ctx context.Context, cartID, sagaID, token string, ref domain.CreditReferral) error {
	if m.startReferredSaga != nil {
		return m.startReferredSaga(ctx, cartID, sagaID, token, ref)
	}
	return nil
}

func (m *mockSagaUseCase) HandleOrderHeld(ctx context.Context, sagaID, orderID string) error {
	if m.handleOrderHeld != nil {
		return m.handleOrderHeld(ctx, sagaID, orderID)
	}
	return nil
}

func (m *mockSagaUseCase) HandleOrderReviewed(ctx context.Context, sagaID, orderID, decision, result, reason string) error {
	if m.handleOrderReviewed != nil {
		return m.handleOrderReviewed(ctx, sagaID, orderID, decision, result, reason)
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
		{"OrderCreated", rabbitmq.EvtOrderManagementCreated, []byte(`{"sagaId": "s1", "orderId": "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"}`)},
		{"OrderHeld", rabbitmq.EvtOrderManagementHeld, []byte(`{"sagaId": "s1", "orderId": "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"}`)},
		{"OrderReviewed", rabbitmq.EvtOrderManagementReviewed, []byte(`{"sagaId": "s1", "orderId": "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22", "decision": "approved", "result": "applied"}`)},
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
		{"UnmarshalError", []byte(`invalid`), nil, true}, // Returns nil on unmarshal err
		{"MalformedSagaId", []byte(`{"cartId": "c1", "sagaId": "not-a-uuid"}`), errors.New("must not be called"), true},
		{"UseCaseError", []byte(`{"cartId": "c1"}`), errors.New("err"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				startSaga: func(ctx context.Context, cartID, sagaID, token string) error {
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandleSubmitOrder(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleSubmitOrder() error = %v, expectError %v", err, tt.expectError)
			}
			assertRetryClass(t, tt.name, err)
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
		{"UnmarshalError", []byte(`invalid`), nil, true},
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
			assertRetryClass(t, tt.name, err)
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
		{"UnmarshalError", []byte(`invalid`), nil, true},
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
			assertRetryClass(t, tt.name, err)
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
		{"UnmarshalError", []byte(`invalid`), nil, true},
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
			assertRetryClass(t, tt.name, err)
		})
	}
}

func TestHandlePaymentDeclined(t *testing.T) {
	tests := []struct {
		name        string
		payload     []byte
		mockErr     error
		expectError bool
		wantReason  string
	}{
		{"Success", []byte(`{"sagaId": "s1"}`), nil, false, ""},
		{"SuccessWithSagaId", []byte(`{"cartId": "c1", "sagaId": "s1"}`), nil, false, ""},
		{"ReasonIsPassedOn", []byte(`{"sagaId": "s1", "reason": "AmountAboveThreshold"}`), nil, false, "AmountAboveThreshold"},
		{"UnmarshalError", []byte(`invalid`), nil, true, ""},
		{"UseCaseError", []byte(`{"sagaId": "s1"}`), errors.New("err"), true, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := &mockSagaUseCase{
				handlePaymentDeclined: func(ctx context.Context, sagaID, reason string) error {
					if sagaID != "s1" || reason != tt.wantReason {
						t.Errorf("use case got sagaId %q reason %q, want s1 %q", sagaID, reason, tt.wantReason)
					}
					return tt.mockErr
				},
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			err := h.HandlePaymentDeclined(context.Background(), tt.payload)
			if (err != nil) != tt.expectError {
				t.Errorf("HandlePaymentDeclined() error = %v, expectError %v", err, tt.expectError)
			}
			assertRetryClass(t, tt.name, err)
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
		{"UnmarshalError", []byte(`invalid`), nil, "", false, true},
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
			assertRetryClass(t, tt.name, err)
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
		{"UnmarshalError", `invalid`, nil, false, true},
		{"MissingSagaId", `{"orderId": "` + orderID + `"}`, nil, false, true},
		{"MissingOrderId", `{"sagaId": "` + sagaID + `"}`, nil, false, true},
		{"MalformedOrderId", `{"sagaId": "` + sagaID + `", "orderId": "o1"}`, nil, false, true},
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
			assertRetryClass(t, tt.name, err)
			if called != tt.wantCalled {
				t.Fatalf("use case called = %v, want %v", called, tt.wantCalled)
			}
			if called && (gotSaga != sagaID || gotOrder != orderID) {
				t.Errorf("use case got saga %q order %q", gotSaga, gotOrder)
			}
		})
	}
}

// assertRetryClass: a payload that can never be processed (malformed or incomplete) must be
// permanent so it is dead-lettered at once; a use case failure (e.g. a database error) must stay
// retryable.
func assertRetryClass(t *testing.T, name string, err error) {
	t.Helper()
	switch {
	case strings.HasPrefix(name, "Unmarshal"), strings.HasPrefix(name, "Malformed"), strings.HasPrefix(name, "Missing"):
		if !rabbitmq.IsPermanent(err) {
			t.Errorf("%s: error %v must be permanent (dead-lettered, not retried)", name, err)
		}
	case name == "UseCaseError":
		if rabbitmq.IsPermanent(err) {
			t.Errorf("%s: use case error %v must stay retryable", name, err)
		}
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

type sqlStateError string

func (e sqlStateError) Error() string    { return "ERROR: " + string(e) }
func (e sqlStateError) SQLState() string { return string(e) }

// A transient database error stays retryable; the database rejecting the id itself
// (SQLSTATE 22P02, e.g. a non-uuid sagaId) is permanent and dead-lettered at once.
func TestSagaHandlersClassifyDatabaseErrors(t *testing.T) {
	const id = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	for name, tc := range map[string]struct {
		state     string
		permanent bool
	}{
		"invalid uuid syntax": {"22P02", true},
		"deadlock":            {"40P01", false},
		"connection failure":  {"08006", false},
	} {
		t.Run(name, func(t *testing.T) {
			fail := func(context.Context, string) error { return sqlStateError(tc.state) }
			uc := &mockSagaUseCase{
				handleInventoryReserved: fail,
				handlePaymentAuthorized: fail,
				startSaga:               func(context.Context, string, string, string) error { return sqlStateError(tc.state) },
			}
			h := NewRabbitMQHandler(uc, &mockPublisher{})
			ctx := context.Background()
			for hname, err := range map[string]error{
				"submit":    h.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1","sagaId":"`+id+`"}`)),
				"reserved":  h.HandleInventoryReserved(ctx, []byte(`{"orderId":"`+id+`"}`)),
				"authorize": h.HandlePaymentAuthorized(ctx, []byte(`{"sagaId":"`+id+`"}`)),
			} {
				if err == nil || rabbitmq.IsPermanent(err) != tc.permanent {
					t.Errorf("%s: %s error %v: permanent = %v, want %v", hname, tc.state, err, rabbitmq.IsPermanent(err), tc.permanent)
				}
			}
		})
	}
}

func TestHandleQuoteAccepted(t *testing.T) {
	const quoteID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a33"
	ok := `{"quoteId":"` + quoteID + `","cartId":"c1","cartVersion":2,"customerId":"u1","items":[{"id":"i1","offeringId":"o1","quantity":1,"unitAmount":10,"currency":"EUR"}],"totals":{"net":10,"tax":2,"gross":12,"taxRate":0.2,"currency":"EUR"}}`
	tests := []struct {
		name    string
		payload string
		mockErr error
		wantErr bool
		started bool
	}{
		{"Success", ok, nil, false, true},
		{"UnmarshalError", `invalid`, nil, true, false},
		{"MalformedQuoteId", `{"quoteId":"nope","cartId":"c1","items":[{"id":"i"}]}`, nil, true, false},
		{"MissingCartId", `{"quoteId":"` + quoteID + `","items":[{"id":"i"}]}`, nil, true, false},
		{"MissingCustomerId", `{"quoteId":"` + quoteID + `","cartId":"c1","items":[{"id":"i"}],"totals":{"gross":1}}`, nil, true, false},
		{"MissingBlankCustomerId", `{"quoteId":"` + quoteID + `","cartId":"c1","customerId":"  ","items":[{"id":"i"}],"totals":{"gross":1}}`, nil, true, false},
		{"MissingItems", `{"quoteId":"` + quoteID + `","cartId":"c1","customerId":"u1","items":[]}`, nil, true, false},
		{"MalformedNegativeTotal", `{"quoteId":"` + quoteID + `","cartId":"c1","customerId":"u1","items":[{"id":"i"}],"totals":{"gross":-1}}`, nil, true, false},
		{"UseCaseError", ok, errors.New("db"), true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *domain.AcceptedQuote
			uc := &mockSagaUseCase{startSagaFromQuote: func(_ context.Context, q domain.AcceptedQuote) error {
				got = &q
				return tt.mockErr
			}}
			err := NewRabbitMQHandler(uc, &mockPublisher{}).HandleQuoteAccepted(context.Background(), []byte(tt.payload))
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			assertRetryClass(t, tt.name, err)
			if (got != nil) != tt.started {
				t.Errorf("use case called = %v, want %v", got != nil, tt.started)
			}
			if tt.name == "Success" && (got.QuoteID != quoteID || got.CartID != "c1" || got.CartVersion != 2 || got.Totals.Gross != 12 || len(got.Items) != 1) {
				t.Errorf("quote = %+v", got)
			}
		})
	}
}

func TestHandleSubmitOrder_AReferredCheckoutStartsAHeldSaga(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	var gotCart, gotSaga string
	var gotRef domain.CreditReferral
	uc := &mockSagaUseCase{
		startSaga: func(context.Context, string, string, string) error {
			t.Error("a referred checkout must not start an ordinary saga")
			return nil
		},
		startReferredSaga: func(_ context.Context, cartID, sagaID, _ string, ref domain.CreditReferral) error {
			gotCart, gotSaga, gotRef = cartID, sagaID, ref
			return nil
		},
	}
	h := NewRabbitMQHandler(uc, &mockPublisher{})

	payload := `{"cartId":"c1","sagaId":"` + sagaID + `","creditReferral":{"reasons":["ARREARS"]}}`
	if err := h.HandleSubmitOrder(context.Background(), []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if gotCart != "c1" || gotSaga != sagaID || len(gotRef.Reasons) != 1 || gotRef.Reasons[0] != "ARREARS" {
		t.Errorf("started %q %q %+v", gotCart, gotSaga, gotRef)
	}

	uc.startReferredSaga = func(context.Context, string, string, string, domain.CreditReferral) error { return errors.New("db") }
	err := h.HandleSubmitOrder(context.Background(), []byte(payload))
	if err == nil || rabbitmq.IsPermanent(err) {
		t.Errorf("a failed start must be retried, got %v", err)
	}
}

func TestHandleOrderHeldAndReviewed(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	const orderID = "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	tests := []struct {
		name        string
		payload     string
		mockErr     error
		wantCalled  bool
		expectError bool
	}{
		{"Success", `{"sagaId":"` + sagaID + `","orderId":"` + orderID + `","decision":"approved","result":"applied"}`, nil, true, false},
		{"UnmarshalError", `invalid`, nil, false, true},
		{"MissingSagaId", `{"orderId":"` + orderID + `"}`, nil, false, true},
		{"MalformedOrderId", `{"sagaId":"` + sagaID + `","orderId":"o1"}`, nil, false, true},
		{"UseCaseError", `{"sagaId":"` + sagaID + `","orderId":"` + orderID + `"}`, errors.New("err"), true, true},
	}
	for _, tt := range tests {
		t.Run("held "+tt.name, func(t *testing.T) {
			var called bool
			var gotSaga, gotOrder string
			uc := &mockSagaUseCase{handleOrderHeld: func(_ context.Context, s, o string) error {
				called, gotSaga, gotOrder = true, s, o
				return tt.mockErr
			}}
			err := NewRabbitMQHandler(uc, &mockPublisher{}).HandleOrderHeld(context.Background(), []byte(tt.payload))
			if (err != nil) != tt.expectError {
				t.Errorf("error = %v, expectError %v", err, tt.expectError)
			}
			assertRetryClass(t, tt.name, err)
			if called != tt.wantCalled || (called && (gotSaga != sagaID || gotOrder != orderID)) {
				t.Errorf("called = %v with %q %q", called, gotSaga, gotOrder)
			}
		})
		t.Run("reviewed "+tt.name, func(t *testing.T) {
			var called bool
			var got [4]string
			uc := &mockSagaUseCase{handleOrderReviewed: func(_ context.Context, s, o, d, r, why string) error {
				called, got = true, [4]string{s, o, d, r}
				if why != "" {
					t.Errorf("reason = %q, want none", why)
				}
				return tt.mockErr
			}}
			err := NewRabbitMQHandler(uc, &mockPublisher{}).HandleOrderReviewed(context.Background(), []byte(tt.payload))
			if (err != nil) != tt.expectError {
				t.Errorf("error = %v, expectError %v", err, tt.expectError)
			}
			assertRetryClass(t, tt.name, err)
			if called != tt.wantCalled {
				t.Fatalf("called = %v", called)
			}
			if called && tt.name == "Success" && got != [4]string{sagaID, orderID, "approved", "applied"} {
				t.Errorf("got %v", got)
			}
		})
	}
}

// The reason of the review answer reaches the use case: it is how an automatic expiry is told from
// an operator's rejection.
func TestHandleOrderReviewed_PassesTheReason(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	const orderID = "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	var got string
	uc := &mockSagaUseCase{handleOrderReviewed: func(_ context.Context, _, _, _, _, reason string) error {
		got = reason
		return nil
	}}
	payload := `{"sagaId":"` + sagaID + `","orderId":"` + orderID + `","decision":"rejected","result":"applied","reason":"review expired"}`
	if err := NewRabbitMQHandler(uc, &mockPublisher{}).HandleOrderReviewed(context.Background(), []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if got != "review expired" {
		t.Errorf("reason = %q", got)
	}
}

// The checkout command's paymentMethodToken reaches the saga as given; one that is present but not
// a provider token's shape is dead-lettered at once (no retry can fix it) and is never logged whole.
func TestHandleSubmitOrder_PaymentMethodToken(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	type call struct {
		referred bool
		token    string
	}
	run := func(payload string) (calls []call, logs string, err error) {
		uc := &mockSagaUseCase{
			startSaga: func(_ context.Context, _, _, token string) error {
				calls = append(calls, call{false, token})
				return nil
			},
			startReferredSaga: func(_ context.Context, _, _, token string, _ domain.CreditReferral) error {
				calls = append(calls, call{true, token})
				return nil
			},
		}
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(old)
		err = NewRabbitMQHandler(uc, &mockPublisher{}).HandleSubmitOrder(context.Background(), []byte(payload))
		return calls, buf.String(), err
	}

	calls, logs, err := run(`{"cartId":"c1","sagaId":"` + sagaID + `","paymentMethodToken":"tok_mock_visa_4242"}`)
	if err != nil || len(calls) != 1 || calls[0] != (call{false, "tok_mock_visa_4242"}) {
		t.Fatalf("checkout: %v %+v", err, calls)
	}
	if strings.Contains(logs, "tok_mock_visa_4242") || !strings.Contains(logs, "tok_***4242") {
		t.Errorf("the saga start must log the token masked only: %s", logs)
	}

	calls, _, err = run(`{"cartId":"c1","sagaId":"` + sagaID + `","paymentMethodToken":"tok_mock_visa_4242","creditReferral":{"reasons":["ARREARS"]}}`)
	if err != nil || len(calls) != 1 || calls[0] != (call{true, "tok_mock_visa_4242"}) {
		t.Fatalf("referred checkout: %v %+v", err, calls)
	}

	// No token: a free cart is a valid checkout; the saga judges at its PAYMENT step.
	calls, _, err = run(`{"cartId":"c1","sagaId":"` + sagaID + `"}`)
	if err != nil || len(calls) != 1 || calls[0].token != "" {
		t.Fatalf("no token: %v %+v", err, calls)
	}

	for _, bad := range []string{"4111111111111111", "tkn_1", "has space in it", strings.Repeat("a", 101)} {
		calls, logs, err = run(`{"cartId":"c1","sagaId":"` + sagaID + `","paymentMethodToken":"` + bad + `"}`)
		if len(calls) != 0 || err == nil || !rabbitmq.IsPermanent(err) {
			t.Errorf("token %q: want a permanent refusal and no saga, got %v %+v", bad, err, calls)
		}
		if strings.Contains(logs, bad) || strings.Contains(err.Error(), bad) {
			t.Errorf("token %q leaked into the log or error: %s / %v", bad, logs, err)
		}
	}
}
